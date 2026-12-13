package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Closed governed database remediation action kinds (matching db_remediation_actions CHECK).
const (
	DBRemActionMySQLKillQuery      = "mysql_kill_query"
	DBRemActionMySQLKillConnection = "mysql_kill_connection"
	DBRemActionTiDBKillQuery       = "tidb_kill_query"
	DBRemActionTiDBKillConnection  = "tidb_kill_connection"
	DBRemActionPGCancelBackend     = "pg_cancel_backend"
	DBRemActionPGTerminateBackend  = "pg_terminate_backend"
)

// Closed governed database remediation lifecycle statuses.
const (
	DBRemStatusIntentCommitted = "intent_committed"
	DBRemStatusRejectedStale   = "rejected_stale"
	DBRemStatusDelivered       = "delivered"
	DBRemStatusObservedEnded   = "observed_ended"
	DBRemStatusNotFound        = "not_found"
	DBRemStatusFailed          = "failed"
	DBRemStatusUnknown         = "unknown"

	MinDBRemReasonRunes      = 10
	MaxDBRemReasonRunes      = 500
	MaxDBRemIdempotencyBytes = 64
	MaxDBRemHandleBytes      = 4096
)

// DBRemediationFingerprint holds non-SQL session identity metadata verified
// immediately before remediation dispatch and stored durably in fingerprint_json.
type DBRemediationFingerprint struct {
	SessionID    string     `json:"sessionId"`
	ThreadID     *uint64    `json:"threadId,omitempty"`
	EventID      *uint64    `json:"eventId,omitempty"`
	DBUser       string     `json:"dbUser,omitempty"`
	Instance     string     `json:"instance,omitempty"`
	DatID        *uint32    `json:"datid,omitempty"`
	UseSysID     *uint32    `json:"usesysid,omitempty"`
	BackendType  string     `json:"backendType,omitempty"`
	BackendStart *time.Time `json:"backendStart,omitempty"`
	XactStart    *time.Time `json:"xactStart,omitempty"`
	QueryStart   *time.Time `json:"queryStart,omitempty"`
	TxnStart     string     `json:"txnStart,omitempty"`
}

// DBRemediationCreateRequest is the input for POST /databases/{id}/remediations.
type DBRemediationCreateRequest struct {
	ActionKind        string  `json:"actionKind"`
	ObservationHandle string  `json:"observationHandle"`
	Reason            string  `json:"reason"`
	IdempotencyKey    string  `json:"idempotencyKey"`
	TOTPCode          string  `json:"totpCode,omitempty"`
	LinkedIncidentID  *uint64 `json:"linkedIncidentId,omitempty"`
}

// DBRemediationAction is one durable governed database remediation ledger record.
type DBRemediationAction struct {
	ID                      uint64          `json:"id"`
	ActionKey               string          `json:"actionKey"`
	IdempotencyKey          string          `json:"idempotencyKey"`
	ResourceID              uint64          `json:"resourceId"`
	TargetGeneration        uint64          `json:"targetGeneration"`
	Engine                  string          `json:"engine"`
	ActionKind              string          `json:"actionKind"`
	TargetSessionRef        string          `json:"targetSessionRef"`
	ObservationHandleSHA256 string          `json:"-"`
	FingerprintJSON         json.RawMessage `json:"fingerprintJson"`
	Reason                  string          `json:"reason"`
	ActorUserID             uint64          `json:"actorUserId"`
	StepUpProofRef          string          `json:"stepUpProofRef"`
	Status                  string          `json:"status"`
	OutcomeCode             *string         `json:"outcomeCode"`
	OutcomeSummary          string          `json:"outcomeSummary"`
	LinkedIncidentID        *uint64         `json:"linkedIncidentId"`
	CreatedAt               time.Time       `json:"createdAt"`
	UpdatedAt               time.Time       `json:"updatedAt"`
}

// RedactRemediationActionForScopedViewer strips instance-wide session identity
// details from a remediation ledger entry for scoped non-admin operators while
// preserving governance metadata (actionKey, actionKind, status, outcomeCode,
// actorUserId, timestamps).
func RedactRemediationActionForScopedViewer(a DBRemediationAction) DBRemediationAction {
	a.TargetSessionRef = ""
	a.FingerprintJSON = json.RawMessage("{}")
	return a
}

// DBRemediationListResponse is returned by GET /databases/{id}/remediations.
type DBRemediationListResponse struct {
	ResourceID            uint64                `json:"resourceId"`
	TargetGeneration      uint64                `json:"targetGeneration"`
	DetailRedactedByScope bool                  `json:"detailRedactedByScope,omitempty"`
	Items                 []DBRemediationAction `json:"items"`
	PageInfo              PageInfo              `json:"pageInfo"`
}

// ValidateDBRemediationActionKind validates a closed remediation action kind.
func ValidateDBRemediationActionKind(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case DBRemActionMySQLKillQuery,
		DBRemActionMySQLKillConnection,
		DBRemActionTiDBKillQuery,
		DBRemActionTiDBKillConnection,
		DBRemActionPGCancelBackend,
		DBRemActionPGTerminateBackend:
		return v, nil
	default:
		return "", errors.New("actionKind must be one of mysql_kill_query, mysql_kill_connection, tidb_kill_query, tidb_kill_connection, pg_cancel_backend, pg_terminate_backend")
	}
}

// IsHardTerminateAction reports whether actionKind terminates a whole DB connection.
func IsHardTerminateAction(actionKind string) bool {
	switch actionKind {
	case DBRemActionMySQLKillConnection, DBRemActionTiDBKillConnection, DBRemActionPGTerminateBackend:
		return true
	default:
		return false
	}
}

// EngineForRemediationAction returns the required engine for actionKind.
func EngineForRemediationAction(actionKind string) string {
	switch actionKind {
	case DBRemActionMySQLKillQuery, DBRemActionMySQLKillConnection:
		return DBDiagEngineMySQL
	case DBRemActionTiDBKillQuery, DBRemActionTiDBKillConnection:
		return DBDiagEngineTiDB
	case DBRemActionPGCancelBackend, DBRemActionPGTerminateBackend:
		return DBDiagEnginePostgreSQL
	default:
		return ""
	}
}

// ValidateDBRemediationReason validates mandatory plain-text justification (10..500 runes).
func ValidateDBRemediationReason(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(trimmed)
	if n < MinDBRemReasonRunes || n > MaxDBRemReasonRunes {
		return "", fmt.Errorf("reason must be between %d and %d characters", MinDBRemReasonRunes, MaxDBRemReasonRunes)
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return "", errors.New("reason must not contain control characters")
		}
	}
	return trimmed, nil
}

// ValidateDBRemediationIdempotencyKey validates a 1..64 ASCII idempotency token.
func ValidateDBRemediationIdempotencyKey(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > MaxDBRemIdempotencyBytes {
		return "", fmt.Errorf("idempotencyKey must be between 1 and %d ASCII characters", MaxDBRemIdempotencyBytes)
	}
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		ok := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') ||
			ch == '-' || ch == '_' || ch == '.' || ch == ':'
		if !ok {
			return "", errors.New("idempotencyKey must contain only ASCII letters, digits, '-', '_', '.', or ':'")
		}
	}
	return trimmed, nil
}
