package service

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// CIWebhookHeaders carries inbound provider authentication and delivery headers
// for POST /api/v1/ci-webhooks/{integrationKey}.
type CIWebhookHeaders struct {
	GitHubSignature256     string
	GitHubDelivery         string
	GitLabToken            string
	BearerToken            string
	ControlHubTimestamp    string
	ControlHubSignature256 string
}

// NormalizedCIEvent is the provider-agnostic deployment and optional change
// transition receipt extracted from an authenticated CI/CD webhook.
type NormalizedCIEvent struct {
	EventID         string
	ServiceID       *uint64
	ServiceName     string
	ExternalSystem  string
	ExternalValue   string
	EnvironmentID   *uint64
	EnvironmentSlug string
	Status          string
	DeployedAt      time.Time
	SourceURL       string
	ChangeID        *uint64
	ChangeKey       string
	PipelineName    string
}

// VerifyCIWebhookAuth performs constant-time provider-specific authentication
// over rawBody using the integration's stored digest and Vault-decrypted secret.
func VerifyCIWebhookAuth(
	rec *model.CIIntegrationRecord,
	secretPlain string,
	headers CIWebhookHeaders,
	rawBody []byte,
	now time.Time,
) bool {
	if rec == nil || !rec.IsActive || secretPlain == "" {
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		return false
	}

	switch rec.Provider {
	case model.CIProviderGitHubActions:
		return verifyGitHubActionsSignature(secretPlain, headers.GitHubSignature256, rawBody)

	case model.CIProviderGitLabCI:
		token := strings.TrimSpace(headers.GitLabToken)
		if token != "" {
			if strings.HasPrefix(token, "chmp_") {
				_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
				return false
			}
			digest := sha256.Sum256([]byte(token))
			if subtle.ConstantTimeCompare(digest[:], rec.SecretSHA256[:]) != 1 {
				return false
			}
			if strings.TrimSpace(headers.ControlHubSignature256) != "" {
				return verifyControlHubCISignature(secretPlain, headers.ControlHubTimestamp, headers.ControlHubSignature256, rawBody, now)
			}
			return true
		}
		if strings.TrimSpace(headers.ControlHubSignature256) != "" {
			return verifyControlHubCISignature(secretPlain, headers.ControlHubTimestamp, headers.ControlHubSignature256, rawBody, now)
		}
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		return false

	case model.CIProviderArgoCD, model.CIProviderGeneric:
		bearer := strings.TrimSpace(headers.BearerToken)
		if bearer != "" {
			if strings.HasPrefix(bearer, "chmp_") {
				_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
				return false
			}
			digest := sha256.Sum256([]byte(bearer))
			if subtle.ConstantTimeCompare(digest[:], rec.SecretSHA256[:]) != 1 {
				return false
			}
			if strings.TrimSpace(headers.ControlHubSignature256) != "" {
				return verifyControlHubCISignature(secretPlain, headers.ControlHubTimestamp, headers.ControlHubSignature256, rawBody, now)
			}
			return true
		}
		if strings.TrimSpace(headers.ControlHubSignature256) != "" {
			return verifyControlHubCISignature(secretPlain, headers.ControlHubTimestamp, headers.ControlHubSignature256, rawBody, now)
		}
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		return false

	default:
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		return false
	}
}

func verifyGitHubActionsSignature(secret, sigHeader string, rawBody []byte) bool {
	sig := strings.TrimSpace(sigHeader)
	if !strings.HasPrefix(sig, "sha256=") {
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		return false
	}
	provided, err := hex.DecodeString(strings.ToLower(strings.TrimPrefix(sig, "sha256=")))
	if err != nil || len(provided) != 32 {
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(rawBody)
	return subtle.ConstantTimeCompare(provided, mac.Sum(nil)) == 1
}

func verifyControlHubCISignature(secret, tsHeader, sigHeader string, rawBody []byte, now time.Time) bool {
	tsStr := strings.TrimSpace(tsHeader)
	sig := strings.TrimSpace(sigHeader)
	if tsStr == "" || !strings.HasPrefix(sig, "sha256=") {
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		return false
	}
	tsUnix, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		return false
	}
	delta := now.UTC().Unix() - tsUnix
	if delta < 0 {
		delta = -delta
	}
	if delta > model.CIWebhookHMACReplayWindowSecs {
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		return false
	}
	provided, err := hex.DecodeString(strings.ToLower(strings.TrimPrefix(sig, "sha256=")))
	if err != nil || len(provided) != 32 {
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(tsStr))
	_, _ = mac.Write([]byte("."))
	_, _ = mac.Write(rawBody)
	return subtle.ConstantTimeCompare(provided, mac.Sum(nil)) == 1
}

type ciWebhookRawPayload struct {
	EventID         string  `json:"eventId"`
	ServiceID       *uint64 `json:"serviceId"`
	ServiceName     string  `json:"serviceName"`
	ExternalSystem  string  `json:"externalSystem"`
	ExternalValue   string  `json:"externalValue"`
	EnvironmentID   *uint64 `json:"environmentId"`
	EnvironmentSlug string  `json:"environmentSlug"`
	Environment     string  `json:"environment"`
	Status          string  `json:"status"`
	DeployedAt      string  `json:"deployedAt"`
	SourceURL       string  `json:"sourceUrl"`
	ChangeID        *uint64 `json:"changeId"`
	ChangeKey       string  `json:"changeKey"`
	PipelineName    string  `json:"pipelineName"`

	// Native GitHub deployment_status / workflow_run fields:
	DeploymentStatus *struct {
		ID          uint64 `json:"id"`
		State       string `json:"state"`
		Environment string `json:"environment"`
		TargetURL   string `json:"target_url"`
		UpdatedAt   string `json:"updated_at"`
	} `json:"deployment_status"`
	Deployment *struct {
		ID          uint64 `json:"id"`
		Environment string `json:"environment"`
		SHA         string `json:"sha"`
	} `json:"deployment"`
	Repository *struct {
		Name     string `json:"name"`
		FullName string `json:"full_name"`
		HTMLURL  string `json:"html_url"`
	} `json:"repository"`

	// Native GitLab deployment/pipeline fields:
	ObjectKind   string `json:"object_kind"`
	DeploymentID uint64 `json:"deployment_id"`
	Project      *struct {
		Name   string `json:"name"`
		WebURL string `json:"web_url"`
	} `json:"project"`
	CommitURL string `json:"commit_url"`

	// Native ArgoCD app notification fields:
	App *struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Status struct {
			Sync struct {
				Status string `json:"status"`
			} `json:"sync"`
			OperationState struct {
				Phase      string `json:"phase"`
				FinishedAt string `json:"finishedAt"`
			} `json:"operationState"`
		} `json:"status"`
	} `json:"app"`
}

// ParseCIWebhookPayload normalizes either canonical ControlHub CI JSON or
// native GitHub Actions, GitLab CI, and ArgoCD webhook envelopes.
func ParseCIWebhookPayload(provider string, headers CIWebhookHeaders, rawBody []byte, now time.Time) (NormalizedCIEvent, error) {
	var raw ciWebhookRawPayload
	if err := json.Unmarshal(rawBody, &raw); err != nil {
		return NormalizedCIEvent{}, fmt.Errorf("%w: malformed CI webhook JSON payload", ErrValidationFailed)
	}

	ev := NormalizedCIEvent{
		EventID:         strings.TrimSpace(raw.EventID),
		ServiceID:       raw.ServiceID,
		ServiceName:     strings.TrimSpace(raw.ServiceName),
		ExternalSystem:  strings.TrimSpace(raw.ExternalSystem),
		ExternalValue:   strings.TrimSpace(raw.ExternalValue),
		EnvironmentID:   raw.EnvironmentID,
		EnvironmentSlug: firstNonEmpty(raw.EnvironmentSlug, raw.Environment),
		SourceURL:       strings.TrimSpace(raw.SourceURL),
		ChangeID:        raw.ChangeID,
		ChangeKey:       strings.ToUpper(strings.TrimSpace(raw.ChangeKey)),
		PipelineName:    strings.TrimSpace(raw.PipelineName),
	}
	rawStatus := strings.TrimSpace(raw.Status)
	rawTime := strings.TrimSpace(raw.DeployedAt)

	switch provider {
	case model.CIProviderGitHubActions:
		if raw.DeploymentStatus != nil {
			if rawStatus == "" {
				rawStatus = raw.DeploymentStatus.State
			}
			if ev.EnvironmentSlug == "" {
				ev.EnvironmentSlug = strings.TrimSpace(raw.DeploymentStatus.Environment)
			}
			if ev.SourceURL == "" {
				ev.SourceURL = strings.TrimSpace(raw.DeploymentStatus.TargetURL)
			}
			if rawTime == "" {
				rawTime = strings.TrimSpace(raw.DeploymentStatus.UpdatedAt)
			}
			if ev.EventID == "" && raw.DeploymentStatus.ID > 0 {
				ev.EventID = fmt.Sprintf("gh-ds-%d", raw.DeploymentStatus.ID)
			}
		}
		if raw.Deployment != nil {
			if ev.EnvironmentSlug == "" {
				ev.EnvironmentSlug = strings.TrimSpace(raw.Deployment.Environment)
			}
			if ev.SourceURL == "" && raw.Repository != nil && raw.Repository.HTMLURL != "" && len(raw.Deployment.SHA) == 40 {
				ev.SourceURL = strings.TrimRight(raw.Repository.HTMLURL, "/") + "/commit/" + raw.Deployment.SHA
			}
		}
		if ev.ServiceName == "" && raw.Repository != nil {
			ev.ServiceName = strings.TrimSpace(raw.Repository.Name)
		}
		if ev.EventID == "" && strings.TrimSpace(headers.GitHubDelivery) != "" {
			ev.EventID = sanitizeCIEventID("gh-" + headers.GitHubDelivery)
		}

	case model.CIProviderGitLabCI:
		if ev.EventID == "" && raw.DeploymentID > 0 {
			ev.EventID = fmt.Sprintf("gl-dep-%d", raw.DeploymentID)
		}
		if ev.ServiceName == "" && raw.Project != nil {
			ev.ServiceName = strings.TrimSpace(raw.Project.Name)
		}
		if ev.SourceURL == "" {
			ev.SourceURL = strings.TrimSpace(raw.CommitURL)
		}

	case model.CIProviderArgoCD:
		if raw.App != nil {
			if ev.ServiceName == "" {
				ev.ServiceName = strings.TrimSpace(raw.App.Metadata.Name)
			}
			if rawStatus == "" {
				rawStatus = firstNonEmpty(raw.App.Status.OperationState.Phase, raw.App.Status.Sync.Status)
			}
			if rawTime == "" {
				rawTime = strings.TrimSpace(raw.App.Status.OperationState.FinishedAt)
			}
		}
	}

	normStatus, err := model.NormalizeCIStatus(rawStatus)
	if err != nil {
		return NormalizedCIEvent{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	ev.Status = normStatus

	if ev.EventID == "" {
		return NormalizedCIEvent{}, fmt.Errorf("%w: eventId is required", ErrValidationFailed)
	}
	if !model.ValidateDeploymentEventID(ev.EventID) {
		return NormalizedCIEvent{}, fmt.Errorf("%w: eventId must be 1..128 alphanumeric/._- characters", ErrValidationFailed)
	}

	if ev.ServiceID != nil && *ev.ServiceID == 0 {
		return NormalizedCIEvent{}, fmt.Errorf("%w: serviceId must be positive", ErrValidationFailed)
	}
	if ev.EnvironmentID != nil && *ev.EnvironmentID == 0 {
		return NormalizedCIEvent{}, fmt.Errorf("%w: environmentId must be positive", ErrValidationFailed)
	}
	if ev.ChangeID != nil && *ev.ChangeID == 0 {
		return NormalizedCIEvent{}, fmt.Errorf("%w: changeId must be positive", ErrValidationFailed)
	}
	if ev.ServiceID == nil && ev.ServiceName == "" && (ev.ExternalSystem == "" || ev.ExternalValue == "") {
		return NormalizedCIEvent{}, fmt.Errorf("%w: serviceId, serviceName, or externalSystem+externalValue is required", ErrValidationFailed)
	}

	if err := model.ValidateDeploymentSourceURL(ev.SourceURL); err != nil {
		return NormalizedCIEvent{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	deployedAt := now.UTC().Truncate(time.Microsecond)
	if rawTime != "" {
		parsedTime, tErr := time.Parse(time.RFC3339, rawTime)
		if tErr != nil {
			return NormalizedCIEvent{}, fmt.Errorf("%w: deployedAt must be RFC3339", ErrValidationFailed)
		}
		deployedAt = parsedTime.UTC().Truncate(time.Microsecond)
	}
	if deployedAt.Year() < 1000 || deployedAt.Year() > 9999 || deployedAt.After(now.UTC().Add(5*time.Minute)) {
		return NormalizedCIEvent{}, fmt.Errorf("%w: deployedAt is out of supported range", ErrValidationFailed)
	}
	ev.DeployedAt = deployedAt
	return ev, nil
}

func sanitizeCIEventID(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
		if b.Len() >= 128 {
			break
		}
	}
	return b.String()
}
