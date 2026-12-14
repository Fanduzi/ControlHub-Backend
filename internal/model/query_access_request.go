// Package model provides domain entities for controlled query access and export approval workflows.
package model

import "time"

// QueryAccessRequestKind classifies a controlled query access approval request.
type QueryAccessRequestKind string

const (
	QueryAccessRequestKindTargetAccess    QueryAccessRequestKind = "target_access"
	QueryAccessRequestKindExportException QueryAccessRequestKind = "export_exception"
)

// Valid reports whether k is a supported query access request kind.
func (k QueryAccessRequestKind) Valid() bool {
	return k == QueryAccessRequestKindTargetAccess || k == QueryAccessRequestKindExportException
}

// QueryAccessRequestStatus is the durable lifecycle status stored on a request.
type QueryAccessRequestStatus string

const (
	QueryAccessRequestStatusPending  QueryAccessRequestStatus = "pending"
	QueryAccessRequestStatusApproved QueryAccessRequestStatus = "approved"
	QueryAccessRequestStatusRejected QueryAccessRequestStatus = "rejected"
	QueryAccessRequestStatusRevoked  QueryAccessRequestStatus = "revoked"
	QueryAccessRequestStatusCanceled QueryAccessRequestStatus = "canceled"
)

// Valid reports whether s is a supported durable request status.
func (s QueryAccessRequestStatus) Valid() bool {
	switch s {
	case QueryAccessRequestStatusPending,
		QueryAccessRequestStatusApproved,
		QueryAccessRequestStatusRejected,
		QueryAccessRequestStatusRevoked,
		QueryAccessRequestStatusCanceled:
		return true
	default:
		return false
	}
}

// QueryAccessRequestEffectiveStatus is the derived view status reflecting grant
// expiration without mutating stored rows.
type QueryAccessRequestEffectiveStatus string

const (
	QueryAccessRequestEffectiveStatusPending  QueryAccessRequestEffectiveStatus = "pending"
	QueryAccessRequestEffectiveStatusActive   QueryAccessRequestEffectiveStatus = "active"
	QueryAccessRequestEffectiveStatusExpired  QueryAccessRequestEffectiveStatus = "expired"
	QueryAccessRequestEffectiveStatusRejected QueryAccessRequestEffectiveStatus = "rejected"
	QueryAccessRequestEffectiveStatusRevoked  QueryAccessRequestEffectiveStatus = "revoked"
	QueryAccessRequestEffectiveStatusCanceled QueryAccessRequestEffectiveStatus = "canceled"
)

const (
	QueryAccessDuration60Minutes   = 60
	QueryAccessDuration240Minutes  = 240
	QueryAccessDuration1440Minutes = 1440

	QueryAccessMaxReasonRunes       = 500
	QueryAccessMaxDecisionNoteRunes = 500
	QueryAccessMaxDatabaseNameRunes = 128
	QueryAccessListLimit            = 200
)

// IsAllowedQueryAccessDuration reports whether minutes is one of the fixed
// allowed time-bounded grant durations (60, 240, or 1440 minutes).
func IsAllowedQueryAccessDuration(minutes int) bool {
	return minutes == QueryAccessDuration60Minutes ||
		minutes == QueryAccessDuration240Minutes ||
		minutes == QueryAccessDuration1440Minutes
}

// ComputeQueryAccessEffectiveStatus derives the current effective status of a
// request from its durable status, optional expiration time, and current time.
func ComputeQueryAccessEffectiveStatus(status QueryAccessRequestStatus, expiresAt *time.Time, now time.Time) QueryAccessRequestEffectiveStatus {
	if status == QueryAccessRequestStatusApproved {
		if expiresAt != nil && expiresAt.After(now) {
			return QueryAccessRequestEffectiveStatusActive
		}
		return QueryAccessRequestEffectiveStatusExpired
	}
	return QueryAccessRequestEffectiveStatus(status)
}

// QueryAccessRequest is one controlled query access or export exception request.
type QueryAccessRequest struct {
	ID                       uint64                            `json:"id"`
	Kind                     QueryAccessRequestKind            `json:"kind"`
	TargetResourceID         uint64                            `json:"targetResourceId"`
	TargetDisplayName        string                            `json:"targetDisplayName"`
	TargetEngine             string                            `json:"targetEngine"`
	DatabaseName             string                            `json:"databaseName"`
	RequesterUserID          uint64                            `json:"requesterUserId"`
	RequesterEmail           string                            `json:"requesterEmail"`
	ActorMachinePrincipalID  *uint64                           `json:"actorMachinePrincipalId,omitempty"`
	Reason                   string                            `json:"reason"`
	RequestedDurationMinutes int                               `json:"requestedDurationMinutes"`
	Status                   QueryAccessRequestStatus          `json:"status"`
	EffectiveStatus          QueryAccessRequestEffectiveStatus `json:"effectiveStatus"`
	ReviewerUserID           *uint64                           `json:"reviewerUserId"`
	ReviewerEmail            *string                           `json:"reviewerEmail"`
	DecisionNote             string                            `json:"decisionNote"`
	ApprovedDurationMinutes  *int                              `json:"approvedDurationMinutes"`
	ApprovedAt               *time.Time                        `json:"approvedAt"`
	ExpiresAt                *time.Time                        `json:"expiresAt"`
	RevokedAt                *time.Time                        `json:"revokedAt"`
	CreatedAt                time.Time                         `json:"createdAt"`
	UpdatedAt                time.Time                         `json:"updatedAt"`
}

// QueryAccessRequestListResponse is the { items: [...] } envelope for
// GET /query-access-requests.
type QueryAccessRequestListResponse struct {
	Items []QueryAccessRequest `json:"items"`
}

// QueryAccessGrantSummary is the compact active grant projection surfaced on
// QueryTargetGovernance when the authenticated operator holds a live grant.
type QueryAccessGrantSummary struct {
	RequestID    uint64                 `json:"requestId"`
	Kind         QueryAccessRequestKind `json:"kind"`
	DatabaseName string                 `json:"databaseName"`
	ApprovedAt   time.Time              `json:"approvedAt"`
	ExpiresAt    time.Time              `json:"expiresAt"`
}

// QueryAccessRequestCreateInput is the validated payload for submitting a
// query access or export exception request.
type QueryAccessRequestCreateInput struct {
	Kind                     QueryAccessRequestKind `json:"kind"`
	TargetResourceID         uint64                 `json:"targetResourceId"`
	DatabaseName             string                 `json:"databaseName"`
	Reason                   string                 `json:"reason"`
	RequestedDurationMinutes int                    `json:"requestedDurationMinutes"`
}

// QueryAccessRequestApproveInput is the optional payload for approving a request.
type QueryAccessRequestApproveInput struct {
	ApprovedDurationMinutes *int   `json:"approvedDurationMinutes,omitempty"`
	DecisionNote            string `json:"decisionNote,omitempty"`
}

// QueryAccessRequestRejectInput is the payload for rejecting a request.
type QueryAccessRequestRejectInput struct {
	DecisionNote string `json:"decisionNote"`
}

// QueryAccessRequestRevokeInput is the optional payload for revoking an active grant.
type QueryAccessRequestRevokeInput struct {
	DecisionNote string `json:"decisionNote,omitempty"`
}

// QueryAccessRequestListFilter carries optional server-side filters for listing
// query access requests.
type QueryAccessRequestListFilter struct {
	Scope            string
	RequesterUserID  *uint64
	Status           string
	Kind             QueryAccessRequestKind
	TargetResourceID *uint64
}
