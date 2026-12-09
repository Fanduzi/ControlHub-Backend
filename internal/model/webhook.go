package model

import "time"

// Supported governance webhook event types (closed allowlist).
const (
	WebhookEventQueryAccessSubmitted        = "query_access_request.submitted"
	WebhookEventQueryAccessApproved         = "query_access_request.approved"
	WebhookEventQueryAccessRejected         = "query_access_request.rejected"
	WebhookEventQueryAccessRevoked          = "query_access_request.revoked"
	WebhookEventQueryKilled                 = "query_execution.killed"
	WebhookEventUserCreated                 = "user.created"
	WebhookEventUserUpdated                 = "user.updated"
	WebhookEventUserSessionsRevoked         = "user.sessions_revoked"
	GovernanceWebhookEventCredentialRotated = "credential.rotated"
	WebhookEventTestPing                    = "webhook.test"
)

// SupportedGovernanceWebhookEvents returns the ordered closed allowlist of
// subscribable governance event types.
func SupportedGovernanceWebhookEvents() []string {
	return []string{
		WebhookEventQueryAccessSubmitted,
		WebhookEventQueryAccessApproved,
		WebhookEventQueryAccessRejected,
		WebhookEventQueryAccessRevoked,
		WebhookEventQueryKilled,
		WebhookEventUserCreated,
		WebhookEventUserUpdated,
		WebhookEventUserSessionsRevoked,
		GovernanceWebhookEventCredentialRotated,
	}
}

// IsSupportedGovernanceWebhookEvent reports whether eventType is in the closed
// subscribable event allowlist.
func IsSupportedGovernanceWebhookEvent(eventType string) bool {
	switch eventType {
	case WebhookEventQueryAccessSubmitted,
		WebhookEventQueryAccessApproved,
		WebhookEventQueryAccessRejected,
		WebhookEventQueryAccessRevoked,
		WebhookEventQueryKilled,
		WebhookEventUserCreated,
		WebhookEventUserUpdated,
		WebhookEventUserSessionsRevoked,
		GovernanceWebhookEventCredentialRotated:
		return true
	default:
		return false
	}
}

// GovernanceWebhook is the non-secret API representation of a configured
// outbound governance webhook. Signing secrets are never returned by any API.
type GovernanceWebhook struct {
	ID                 uint64     `json:"id"`
	Name               string     `json:"name"`
	URL                string     `json:"url"`
	HasSigningSecret   bool       `json:"hasSigningSecret"`
	EventTypes         []string   `json:"eventTypes"`
	IsActive           bool       `json:"isActive"`
	CreatedByUserID    uint64     `json:"createdByUserId"`
	CreatedAt          time.Time  `json:"createdAt"`
	UpdatedAt          time.Time  `json:"updatedAt"`
	LastDeliveryAt     *time.Time `json:"lastDeliveryAt"`
	LastDeliveryStatus *string    `json:"lastDeliveryStatus"`
	LastDeliveryCode   *int       `json:"lastDeliveryCode"`
}

// GovernanceWebhookRecord is the internal storage model including the
// encrypted signing secret ciphertext. Never serialize this type into API responses.
type GovernanceWebhookRecord struct {
	GovernanceWebhook
	SigningSecretCiphertext string `json:"-"`
}

// GovernanceWebhookCreateInput carries caller-supplied fields for POST /admin/webhooks.
type GovernanceWebhookCreateInput struct {
	Name          string   `json:"name"`
	URL           string   `json:"url"`
	SigningSecret string   `json:"signingSecret"`
	EventTypes    []string `json:"eventTypes"`
	IsActive      *bool    `json:"isActive,omitempty"`
}

// GovernanceWebhookUpdateInput carries caller-supplied fields for PATCH /admin/webhooks/{id}.
type GovernanceWebhookUpdateInput struct {
	Name          *string   `json:"name,omitempty"`
	URL           *string   `json:"url,omitempty"`
	SigningSecret *string   `json:"signingSecret,omitempty"`
	EventTypes    *[]string `json:"eventTypes,omitempty"`
	IsActive      *bool     `json:"isActive,omitempty"`
}

// GovernanceWebhookTestResult reports the outcome of POST /admin/webhooks/{id}/test.
type GovernanceWebhookTestResult struct {
	Delivered  bool   `json:"delivered"`
	HTTPStatus *int   `json:"httpStatus"`
	LatencyMs  int64  `json:"latencyMs"`
	ErrorCode  string `json:"errorCode,omitempty"`
	DeliveryID string `json:"deliveryId"`
}

// GovernanceWebhookEvent is a strictly non-secret event payload emitted to
// matching active webhooks. Never place raw SQL, credentials, or tokens in Summary.
type GovernanceWebhookEvent struct {
	EventType        string         `json:"eventType"`
	OccurredAt       time.Time      `json:"occurredAt"`
	ActorUserID      *uint64        `json:"actorUserId,omitempty"`
	TargetResourceID *uint64        `json:"targetResourceId,omitempty"`
	Summary          map[string]any `json:"summary,omitempty"`
}
