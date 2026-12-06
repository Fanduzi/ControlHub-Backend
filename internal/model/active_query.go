// Package model provides domain entities for active query tracking and cancellation.
package model

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// ActiveQueryActorType distinguishes human operator sessions from machine
// principals in live active-query listings.
type ActiveQueryActorType string

const (
	ActiveQueryActorOperator ActiveQueryActorType = "operator"
	ActiveQueryActorMachine  ActiveQueryActorType = "machine"
)

const (
	// ActiveQueryIDPrefix prefixes every generated active query identifier.
	ActiveQueryIDPrefix = "aq_"
	// ActiveQueryIDHexLen is the number of lowercase hex characters after the prefix.
	ActiveQueryIDHexLen = 32
	// ActiveQueryKillStatusCancelRequested is the status reported when cancellation is dispatched.
	ActiveQueryKillStatusCancelRequested = "cancel_requested"
	// MaxKillActiveQueryReasonRunes bounds the trimmed operator kill reason.
	MaxKillActiveQueryReasonRunes = 200
)

// ActiveQueryItem is one in-flight query projected for live operator monitoring.
// It intentionally never carries raw SQL text.
type ActiveQueryItem struct {
	ActiveID                  string               `json:"activeId"`
	TargetResourceID          uint64               `json:"targetResourceId"`
	TargetDisplayName         string               `json:"targetDisplayName"`
	Engine                    string               `json:"engine"`
	Database                  string               `json:"database"`
	Schema                    *string              `json:"schema"`
	ActorType                 ActiveQueryActorType `json:"actorType"`
	ActorUserID               *uint64              `json:"actorUserId"`
	ActorEmail                *string              `json:"actorEmail"`
	ActorMachinePrincipalID   *uint64              `json:"actorMachinePrincipalId"`
	ActorMachinePrincipalName *string              `json:"actorMachinePrincipalName"`
	OwnerUserID               *uint64              `json:"ownerUserId"`
	StartedAt                 time.Time            `json:"startedAt"`
	ElapsedMs                 int64                `json:"elapsedMs"`
	CancelRequested           bool                 `json:"cancelRequested"`
	CanKill                   bool                 `json:"canKill"`
}

// ActiveQueryListResponse wraps the live active-query snapshot returned by GET /query-executions/active.
type ActiveQueryListResponse struct {
	Items []ActiveQueryItem `json:"items"`
}

// KillActiveQueryRequest is the optional JSON body for POST /query-executions/active/{activeId}/kill.
type KillActiveQueryRequest struct {
	Reason string `json:"reason,omitempty"`
}

// KillActiveQueryResult is returned when cancellation has been requested for an active query.
type KillActiveQueryResult struct {
	ActiveID       string    `json:"activeId"`
	Status         string    `json:"status"`
	KilledByUserID uint64    `json:"killedByUserId"`
	KilledAt       time.Time `json:"killedAt"`
}

// IsValidActiveQueryID reports whether id matches ^aq_[0-9a-f]{32}$.
func IsValidActiveQueryID(id string) bool {
	if len(id) != len(ActiveQueryIDPrefix)+ActiveQueryIDHexLen || !strings.HasPrefix(id, ActiveQueryIDPrefix) {
		return false
	}
	for i := len(ActiveQueryIDPrefix); i < len(id); i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// NormalizeKillReason validates and trims an optional kill reason.
func NormalizeKillReason(reason string) (string, error) {
	if !utf8.ValidString(reason) {
		return "", errors.New("reason must be valid UTF-8")
	}
	if strings.IndexByte(reason, 0) >= 0 {
		return "", errors.New("reason must not contain NUL bytes")
	}
	trimmed := strings.TrimSpace(reason)
	if utf8.RuneCountInString(trimmed) > MaxKillActiveQueryReasonRunes {
		return "", fmt.Errorf("reason exceeds %d characters", MaxKillActiveQueryReasonRunes)
	}
	return trimmed, nil
}
