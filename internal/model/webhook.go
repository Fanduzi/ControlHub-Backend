package model

import (
	"fmt"
	"strings"
	"time"
)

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
	WebhookEventSecurityPolicyUpdated       = "security_policy.updated"
	WebhookEventTeamMembershipChanged       = "team.membership_changed"
	WebhookEventWorkbookEngineUpdated       = "workbook_engine.updated"
	WebhookEventIncidentTriggered           = "incident.triggered"
	WebhookEventIncidentAcknowledged        = "incident.acknowledged"
	WebhookEventIncidentMitigated           = "incident.mitigated"
	WebhookEventIncidentResolved            = "incident.resolved"
	WebhookEventIncidentEscalated           = "incident.escalated"
	WebhookEventChangeSubmitted             = "change.submitted"
	WebhookEventChangeApproved              = "change.approved"
	WebhookEventChangeStarted               = "change.started"
	WebhookEventChangeCompleted             = "change.completed"
	WebhookEventChangeFreezeOverride        = "change.freeze_override"
	WebhookEventChangeScheduleHeld          = "change.schedule_held"
	WebhookEventRunbookApprovalRequested    = "runbook.approval_requested"
	WebhookEventRunbookExecuted             = "runbook.executed"
	WebhookEventGovernanceWindowCreated     = "governance_window.created"
	WebhookEventGovernanceWindowCancelled   = "governance_window.cancelled"
	WebhookEventExpiryWarning               = "expiry.warning"
	WebhookEventExpiryCritical              = "expiry.critical"
	WebhookEventDBRemediationExecuted       = "db.remediation.executed"
	WebhookEventGitOpsSQLPRIngested         = "gitops.sql_pr.ingested"
	WebhookEventDataExportSubmitted         = "data_export.submitted"
	WebhookEventDBHealthDigest              = "db.health_digest"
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
		WebhookEventSecurityPolicyUpdated,
		WebhookEventTeamMembershipChanged,
		WebhookEventWorkbookEngineUpdated,
		WebhookEventIncidentTriggered,
		WebhookEventIncidentAcknowledged,
		WebhookEventIncidentMitigated,
		WebhookEventIncidentResolved,
		WebhookEventIncidentEscalated,
		WebhookEventChangeSubmitted,
		WebhookEventChangeApproved,
		WebhookEventChangeStarted,
		WebhookEventChangeCompleted,
		WebhookEventChangeFreezeOverride,
		WebhookEventChangeScheduleHeld,
		WebhookEventRunbookApprovalRequested,
		WebhookEventRunbookExecuted,
		WebhookEventGovernanceWindowCreated,
		WebhookEventGovernanceWindowCancelled,
		WebhookEventExpiryWarning,
		WebhookEventExpiryCritical,
		WebhookEventDBRemediationExecuted,
		WebhookEventGitOpsSQLPRIngested,
		WebhookEventDataExportSubmitted,
		WebhookEventDBHealthDigest,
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
		GovernanceWebhookEventCredentialRotated,
		WebhookEventSecurityPolicyUpdated,
		WebhookEventTeamMembershipChanged,
		WebhookEventWorkbookEngineUpdated,
		WebhookEventIncidentTriggered,
		WebhookEventIncidentAcknowledged,
		WebhookEventIncidentMitigated,
		WebhookEventIncidentResolved,
		WebhookEventIncidentEscalated,
		WebhookEventChangeSubmitted,
		WebhookEventChangeApproved,
		WebhookEventChangeStarted,
		WebhookEventChangeCompleted,
		WebhookEventChangeFreezeOverride,
		WebhookEventChangeScheduleHeld,
		WebhookEventRunbookApprovalRequested,
		WebhookEventRunbookExecuted,
		WebhookEventGovernanceWindowCreated,
		WebhookEventGovernanceWindowCancelled,
		WebhookEventExpiryWarning,
		WebhookEventExpiryCritical,
		WebhookEventDBRemediationExecuted,
		WebhookEventGitOpsSQLPRIngested,
		WebhookEventDataExportSubmitted,
		WebhookEventDBHealthDigest:
		return true
	default:
		return false
	}
}

// Supported outbound governance webhook payload formats (closed allowlist).
const (
	WebhookPayloadFormatControlHub = "controlhub"
	WebhookPayloadFormatSlack      = "slack"
	WebhookPayloadFormatFeishu     = "feishu"
	WebhookPayloadFormatDingTalk   = "dingtalk"
	WebhookPayloadFormatWeCom      = "wecom"
)

// SupportedGovernanceWebhookPayloadFormats returns the ordered closed allowlist
// of outbound governance webhook payload formats.
func SupportedGovernanceWebhookPayloadFormats() []string {
	return []string{
		WebhookPayloadFormatControlHub,
		WebhookPayloadFormatSlack,
		WebhookPayloadFormatFeishu,
		WebhookPayloadFormatDingTalk,
		WebhookPayloadFormatWeCom,
	}
}

// IsSupportedGovernanceWebhookPayloadFormat reports whether format is in the
// closed payload-format allowlist.
func IsSupportedGovernanceWebhookPayloadFormat(format string) bool {
	switch format {
	case WebhookPayloadFormatControlHub,
		WebhookPayloadFormatSlack,
		WebhookPayloadFormatFeishu,
		WebhookPayloadFormatDingTalk,
		WebhookPayloadFormatWeCom:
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
	PayloadFormat      string     `json:"payloadFormat"`
	IsActive           bool       `json:"isActive"`
	TeamID             *uint64    `json:"teamId"`
	CreatedByUserID    uint64     `json:"createdByUserId"`
	CreatedAt          time.Time  `json:"createdAt"`
	UpdatedAt          time.Time  `json:"updatedAt"`
	LastDeliveryAt     *time.Time `json:"lastDeliveryAt"`
	LastDeliveryStatus *string    `json:"lastDeliveryStatus"`
	LastDeliveryCode   *int       `json:"lastDeliveryCode"`
}

// GovernanceWebhookRecord is the internal storage model including the
// encrypted signing secret and encrypted full URL ciphertexts. Never serialize
// this type into API responses.
type GovernanceWebhookRecord struct {
	GovernanceWebhook
	URLCiphertext           string `json:"-"`
	SigningSecretCiphertext string `json:"-"`
}

// GovernanceWebhookCreateInput carries caller-supplied fields for POST /admin/webhooks.
type GovernanceWebhookCreateInput struct {
	Name          string   `json:"name"`
	URL           string   `json:"url"`
	SigningSecret string   `json:"signingSecret"`
	EventTypes    []string `json:"eventTypes"`
	PayloadFormat *string  `json:"payloadFormat,omitempty"`
	IsActive      *bool    `json:"isActive,omitempty"`
	TeamID        *uint64  `json:"teamId,omitempty"`
}

// GovernanceWebhookUpdateInput carries caller-supplied fields for PATCH /admin/webhooks/{id}.
type GovernanceWebhookUpdateInput struct {
	Name          *string   `json:"name,omitempty"`
	URL           *string   `json:"url,omitempty"`
	SigningSecret *string   `json:"signingSecret,omitempty"`
	EventTypes    *[]string `json:"eventTypes,omitempty"`
	PayloadFormat *string   `json:"payloadFormat,omitempty"`
	IsActive      *bool     `json:"isActive,omitempty"`
	TeamID        *uint64   `json:"teamId,omitempty"`
	TeamIDSet     bool      `json:"-"`
}

// GovernanceWebhookDelivery records one terminal outbound delivery or manual
// replay outcome for a governance webhook. PayloadJSON contains only the
// sanitized outbound JSON payload and never signing secrets, DSNs, or tokens.
type GovernanceWebhookDelivery struct {
	ID             uint64    `json:"id"`
	WebhookID      uint64    `json:"webhookId"`
	DeliveryUUID   string    `json:"deliveryUuid"`
	EventType      string    `json:"eventType"`
	PayloadFormat  string    `json:"payloadFormat"`
	Status         string    `json:"status"`
	HTTPStatus     *int      `json:"httpStatus"`
	Attempts       int       `json:"attempts"`
	ErrorSummary   string    `json:"errorSummary"`
	PayloadJSON    string    `json:"payloadJson"`
	ReplayedFromID *uint64   `json:"replayedFromId"`
	OutboxEventID  *uint64   `json:"outboxEventId,omitempty"`
	CreatedAt      time.Time `json:"createdAt"`
	CompletedAt    time.Time `json:"completedAt"`
}

// GovernanceWebhookDeliveryListResponse wraps paginated webhook delivery logs.
type GovernanceWebhookDeliveryListResponse struct {
	Items []GovernanceWebhookDelivery `json:"items"`
}

// GovernanceWebhookTestRequest is the optional request body for
// POST /admin/webhooks/{id}/test allowing operators to preview synthetic
// non-actionable cards for supported test event types.
type GovernanceWebhookTestRequest struct {
	EventType string `json:"eventType,omitempty"`
}

// SupportedGovernanceWebhookTestEventTypes returns the closed allowlist of
// event types accepted by POST /admin/webhooks/{id}/test.
func SupportedGovernanceWebhookTestEventTypes() []string {
	return []string{
		WebhookEventTestPing,
		WebhookEventDataExportSubmitted,
		WebhookEventDBHealthDigest,
	}
}

// NormalizeGovernanceWebhookTestEventType validates an optional eventType for
// POST /admin/webhooks/{id}/test, defaulting empty input to webhook.test.
func NormalizeGovernanceWebhookTestEventType(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return WebhookEventTestPing, nil
	}
	switch v {
	case WebhookEventTestPing, WebhookEventDataExportSubmitted, WebhookEventDBHealthDigest:
		return v, nil
	default:
		return "", fmt.Errorf("eventType must be one of webhook.test, data_export.submitted, or db.health_digest")
	}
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
