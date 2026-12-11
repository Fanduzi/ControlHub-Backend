package model

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	PostmortemDraftStatusDraft    = "draft"
	PostmortemDraftStatusPromoted = "promoted"

	MaxPostmortemDraftEvidenceJSONBytes = 16 * 1024
)

// PostmortemDraft represents one operator's private incident RCA/postmortem
// draft stored in incident_postmortem_drafts (UNIQUE (incident_id, owner_user_id)).
// Personal BYOA tokens may only edit their owner's draft; human operators
// explicitly promote drafts into shared incidents.postmortem_*.
type PostmortemDraft struct {
	ID                      uint64          `json:"id"`
	IncidentID              uint64          `json:"incidentId"`
	OwnerUserID             uint64          `json:"ownerUserId"`
	Summary                 string          `json:"summary"`
	RootCause               string          `json:"rootCause"`
	ActionItems             string          `json:"actionItems"`
	Evidence                json.RawMessage `json:"evidence,omitempty"`
	ActorMachinePrincipalID *uint64         `json:"actorMachinePrincipalId"`
	Status                  string          `json:"status"`
	PromotedAt              *time.Time      `json:"promotedAt"`
	CreatedAt               time.Time       `json:"createdAt"`
	UpdatedAt               time.Time       `json:"updatedAt"`
}

// PostmortemDraftUpsertRequest is the JSON payload for PUT /incidents/{id}/postmortem-draft.
type PostmortemDraftUpsertRequest struct {
	Summary     *string          `json:"summary,omitempty"`
	RootCause   *string          `json:"rootCause,omitempty"`
	ActionItems *string          `json:"actionItems,omitempty"`
	Evidence    *json.RawMessage `json:"evidence,omitempty"`
}

// PostmortemDraftPromoteResponse is returned by human-only POST /incidents/{id}/postmortem-draft/promote.
type PostmortemDraftPromoteResponse struct {
	Incident Incident        `json:"incident"`
	Draft    PostmortemDraft `json:"draft"`
}

// ValidateAndCanonicalizePostmortemEvidence validates optional structured JSON
// evidence metadata (JSON object or array, valid UTF-8, <= 16 KiB) and compacts it.
func ValidateAndCanonicalizePostmortemEvidence(raw *json.RawMessage) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	trimmed := bytes.TrimSpace(*raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if len(trimmed) > MaxPostmortemDraftEvidenceJSONBytes {
		return nil, fmt.Errorf("evidence must not exceed %d bytes", MaxPostmortemDraftEvidenceJSONBytes)
	}
	if !utf8.Valid(trimmed) {
		return nil, fmt.Errorf("evidence must be valid UTF-8")
	}
	if trimmed[0] != '{' && trimmed[0] != '[' {
		return nil, fmt.Errorf("evidence must be a JSON object or array")
	}
	if bytes.IndexByte(trimmed, 0) >= 0 {
		return nil, fmt.Errorf("evidence must not contain NUL bytes")
	}
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, trimmed); err != nil {
		return nil, fmt.Errorf("evidence must be valid JSON")
	}
	out := compacted.String()
	if len(out) > MaxPostmortemDraftEvidenceJSONBytes {
		return nil, fmt.Errorf("evidence must not exceed %d bytes", MaxPostmortemDraftEvidenceJSONBytes)
	}
	return &out, nil
}

// ValidatePostmortemDraftContent validates and normalizes summary, rootCause,
// actionItems, and optional evidence JSON for a personal postmortem draft.
func ValidatePostmortemDraftContent(req PostmortemDraftUpsertRequest) (summary, rootCause, actionItems string, evidenceJSON *string, err error) {
	if req.Summary == nil && req.RootCause == nil && req.ActionItems == nil {
		return "", "", "", nil, fmt.Errorf("at least one of summary, rootCause, or actionItems must be provided")
	}
	if req.Summary != nil {
		summary, err = ValidateIncidentText("summary", *req.Summary, 0, MaxIncidentPostmortemSummaryLen, true)
		if err != nil {
			return "", "", "", nil, err
		}
	}
	if req.RootCause != nil {
		rootCause, err = ValidateIncidentText("rootCause", *req.RootCause, 0, MaxIncidentPostmortemFieldLen, true)
		if err != nil {
			return "", "", "", nil, err
		}
	}
	if req.ActionItems != nil {
		actionItems, err = ValidateIncidentText("actionItems", *req.ActionItems, 0, MaxIncidentPostmortemFieldLen, true)
		if err != nil {
			return "", "", "", nil, err
		}
	}
	if strings.TrimSpace(summary) == "" && strings.TrimSpace(rootCause) == "" && strings.TrimSpace(actionItems) == "" {
		return "", "", "", nil, fmt.Errorf("at least one of summary, rootCause, or actionItems must be non-empty")
	}
	evidenceJSON, err = ValidateAndCanonicalizePostmortemEvidence(req.Evidence)
	if err != nil {
		return "", "", "", nil, err
	}
	return summary, rootCause, actionItems, evidenceJSON, nil
}
