package webhook

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

type interactiveApprovalMeta struct {
	Eligible    bool
	IsApproval  bool
	EntityType  string
	EntityID    uint64
	EntityKey   string
	ConsolePath string
}

// resolveInteractiveApprovalMeta enforces ADR-7 at card-rendering time:
// interactive Approve/Reject buttons are rendered ONLY when:
//  1. EventType is an approval-request event,
//  2. Summary["imApprovalEligible"] is explicitly true,
//  3. Summary["environmentTier"] is strictly staging, development, or test,
//  4. For change.submitted, Summary["riskLevel"] is strictly low or medium, and
//  5. entityType + positive entityId are present.
//
// Production, global (empty tier), high/critical changes, or any non-approval
// event ALWAYS resolve to Eligible=false (informational Console deep-link only).
func resolveInteractiveApprovalMeta(ev model.GovernanceWebhookEvent) interactiveApprovalMeta {
	isApproval := ev.EventType == model.WebhookEventChangeSubmitted ||
		ev.EventType == model.WebhookEventRunbookApprovalRequested ||
		ev.EventType == model.WebhookEventQueryAccessSubmitted
	meta := interactiveApprovalMeta{
		IsApproval:  isApproval,
		EntityType:  summaryString(ev.Summary, "entityType"),
		EntityID:    summaryUint64(ev.Summary, "entityId"),
		EntityKey:   summaryString(ev.Summary, "entityKey"),
		ConsolePath: summaryString(ev.Summary, "consolePath"),
	}
	if !isApproval {
		return meta
	}
	if meta.EntityType == "" && ev.EventType == model.WebhookEventQueryAccessSubmitted {
		meta.EntityType = model.IMCallbackEntityQueryAccessRequest
	}
	if meta.EntityID == 0 {
		meta.EntityID = summaryUint64(ev.Summary, "requestId")
	}
	if meta.ConsolePath == "" {
		switch meta.EntityType {
		case model.IMCallbackEntityChangeRequest:
			if meta.EntityID > 0 {
				meta.ConsolePath = fmt.Sprintf("/changes/%d", meta.EntityID)
			} else {
				meta.ConsolePath = "/changes"
			}
		case model.IMCallbackEntityRunbookExecution:
			meta.ConsolePath = "/runbooks"
		case model.IMCallbackEntityQueryAccessRequest:
			meta.ConsolePath = "/query-access-requests"
		}
	}

	rawEligible, _ := ev.Summary["imApprovalEligible"].(bool)
	if !rawEligible {
		return meta
	}
	if freezeOverride, _ := ev.Summary["freezeOverride"].(bool); freezeOverride {
		return meta
	}
	tier := strings.ToLower(strings.TrimSpace(summaryString(ev.Summary, "environmentTier")))
	switch tier {
	case model.EnvironmentTierStaging, model.EnvironmentTierDevelopment, model.EnvironmentTierTest:
	default:
		return meta
	}
	if ev.EventType == model.WebhookEventChangeSubmitted {
		risk := strings.ToLower(strings.TrimSpace(summaryString(ev.Summary, "riskLevel")))
		if risk != model.ChangeRiskLow && risk != model.ChangeRiskMedium {
			return meta
		}
	}
	if ev.EventType == model.WebhookEventQueryAccessSubmitted {
		reqKind := strings.ToLower(strings.TrimSpace(summaryString(ev.Summary, "kind")))
		if reqKind == "" {
			reqKind = strings.ToLower(strings.TrimSpace(summaryString(ev.Summary, "requestKind")))
		}
		if reqKind != string(model.QueryAccessRequestKindTargetAccess) {
			return meta
		}
	}
	switch meta.EntityType {
	case model.IMCallbackEntityChangeRequest, model.IMCallbackEntityRunbookExecution, model.IMCallbackEntityQueryAccessRequest:
	default:
		return meta
	}
	if meta.EntityID == 0 {
		return meta
	}
	meta.Eligible = true
	return meta
}

func interactiveButtonValueJSON(entityType string, entityID uint64, action string) string {
	raw, _ := json.Marshal(map[string]any{
		"entityType": entityType,
		"entityId":   entityID,
		"action":     action,
	})
	return string(raw)
}

func appendSlackInteractiveBlocks(blocks []map[string]any, ev model.GovernanceWebhookEvent) []map[string]any {
	meta := resolveInteractiveApprovalMeta(ev)
	if !meta.IsApproval {
		return blocks
	}
	if meta.Eligible {
		blocks = append(blocks, map[string]any{
			"type": "actions",
			"elements": []map[string]any{
				{
					"type":      "button",
					"action_id": "controlhub_approve",
					"style":     "primary",
					"text":      map[string]any{"type": "plain_text", "text": "Approve"},
					"value":     interactiveButtonValueJSON(meta.EntityType, meta.EntityID, model.IMCallbackActionApprove),
				},
				{
					"type":      "button",
					"action_id": "controlhub_reject",
					"style":     "danger",
					"text":      map[string]any{"type": "plain_text", "text": "Reject"},
					"value":     interactiveButtonValueJSON(meta.EntityType, meta.EntityID, model.IMCallbackActionReject),
				},
			},
		})
		return blocks
	}
	blocks = append(blocks, map[string]any{
		"type": "section",
		"text": map[string]any{
			"type": "mrkdwn",
			"text": fmt.Sprintf("Console approval with MFA is required: `%s`", escapeMarkdownText(meta.ConsolePath)),
		},
	})
	return blocks
}

func appendFeishuInteractiveElements(elements []map[string]any, ev model.GovernanceWebhookEvent) []map[string]any {
	meta := resolveInteractiveApprovalMeta(ev)
	if !meta.IsApproval {
		return elements
	}
	if meta.Eligible {
		elements = append(elements, map[string]any{
			"tag": "action",
			"actions": []map[string]any{
				{
					"tag":  "button",
					"type": "primary",
					"text": map[string]any{"tag": "plain_text", "content": "Approve"},
					"value": map[string]any{
						"entityType": meta.EntityType,
						"entityId":   meta.EntityID,
						"action":     model.IMCallbackActionApprove,
					},
				},
				{
					"tag":  "button",
					"type": "danger",
					"text": map[string]any{"tag": "plain_text", "content": "Reject"},
					"value": map[string]any{
						"entityType": meta.EntityType,
						"entityId":   meta.EntityID,
						"action":     model.IMCallbackActionReject,
					},
				},
			},
		})
		return elements
	}
	elements = append(elements, map[string]any{
		"tag":     "markdown",
		"content": fmt.Sprintf("**Review in ControlHub Console (MFA required):** `%s`", escapeMarkdownText(meta.ConsolePath)),
	})
	return elements
}

func formatWeComInteractivePayload(deliveryID, occurredAt string, ev model.GovernanceWebhookEvent) ([]byte, bool, error) {
	meta := resolveInteractiveApprovalMeta(ev)
	if !meta.Eligible {
		return nil, false, nil
	}
	subTitle := fmt.Sprintf("Event: %s | Occurred: %s | Delivery: %s", ev.EventType, occurredAt, deliveryID)
	payload, err := json.Marshal(map[string]any{
		"msgtype": "template_card",
		"template_card": map[string]any{
			"card_type": "button_interaction",
			"main_title": map[string]any{
				"title": fmt.Sprintf("ControlHub Approval: %s", escapeMarkdownText(meta.EntityKey)),
				"desc":  truncateRunes(subTitle, 128),
			},
			"task_id": fmt.Sprintf("ch:%s:%d:%s", meta.EntityType, meta.EntityID, deliveryID),
			"button_list": []map[string]any{
				{
					"text":  "Approve",
					"style": 1,
					"key":   fmt.Sprintf("ch:%s:%d:%s", meta.EntityType, meta.EntityID, model.IMCallbackActionApprove),
				},
				{
					"text":  "Reject",
					"style": 3,
					"key":   fmt.Sprintf("ch:%s:%d:%s", meta.EntityType, meta.EntityID, model.IMCallbackActionReject),
				},
			},
		},
	})
	return payload, true, err
}

func formatDingTalkInteractivePayload(deliveryID, occurredAt string, ev model.GovernanceWebhookEvent, mdText string) ([]byte, bool, error) {
	meta := resolveInteractiveApprovalMeta(ev)
	if !meta.Eligible {
		return nil, false, nil
	}
	title := fmt.Sprintf("ControlHub: %s", ev.EventType)
	payload, err := json.Marshal(map[string]any{
		"msgtype": "actionCard",
		"actionCard": map[string]any{
			"title":          title,
			"text":           mdText,
			"btnOrientation": "1",
			"btns": []map[string]any{
				{
					"title":     "Approve",
					"actionURL": fmt.Sprintf("controlhub://im-action/%s/%d/%s", meta.EntityType, meta.EntityID, model.IMCallbackActionApprove),
				},
				{
					"title":     "Reject",
					"actionURL": fmt.Sprintf("controlhub://im-action/%s/%d/%s", meta.EntityType, meta.EntityID, model.IMCallbackActionReject),
				},
			},
		},
	})
	return payload, true, err
}

func appendConsoleApprovalGuidanceLine(lines []string, ev model.GovernanceWebhookEvent) []string {
	meta := resolveInteractiveApprovalMeta(ev)
	if !meta.IsApproval || meta.Eligible {
		return lines
	}
	return append(lines, fmt.Sprintf("- **Console Review (MFA required):** `%s`", escapeMarkdownText(meta.ConsolePath)))
}

func summaryString(summary map[string]any, key string) string {
	if len(summary) == 0 {
		return ""
	}
	raw, ok := summary[key]
	if !ok || raw == nil {
		return ""
	}
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	default:
		return strings.TrimSpace(fmt.Sprintf("%v", v))
	}
}

func summaryUint64(summary map[string]any, key string) uint64 {
	if len(summary) == 0 {
		return 0
	}
	raw, ok := summary[key]
	if !ok || raw == nil {
		return 0
	}
	switch v := raw.(type) {
	case uint64:
		return v
	case int64:
		if v > 0 {
			return uint64(v)
		}
	case int:
		if v > 0 {
			return uint64(v)
		}
	case float64:
		if v > 0 {
			return uint64(v)
		}
	case string:
		if parsed, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64); err == nil {
			return parsed
		}
	}
	return 0
}
