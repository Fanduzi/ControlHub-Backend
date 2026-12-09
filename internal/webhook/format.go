package webhook

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const maxFormattedSummaryValueLen = 256

// FormatPayload renders a sanitized governance event into the requested
// outbound webhook payload format (controlhub, slack, feishu, or dingtalk).
// Empty format defaults to "controlhub" for full backward compatibility.
// Signing secrets, DSNs, and tokens must never appear in the formatted output.
func FormatPayload(format, deliveryID string, ev model.GovernanceWebhookEvent) ([]byte, error) {
	normalized := strings.TrimSpace(strings.ToLower(format))
	if normalized == "" {
		normalized = model.WebhookPayloadFormatControlHub
	}
	occurredAt := ev.OccurredAt.UTC().Format(time.RFC3339)

	switch normalized {
	case model.WebhookPayloadFormatControlHub:
		return json.Marshal(deliveryEnvelope{
			DeliveryID:       deliveryID,
			EventType:        ev.EventType,
			OccurredAt:       occurredAt,
			ActorUserID:      ev.ActorUserID,
			TargetResourceID: ev.TargetResourceID,
			Summary:          ev.Summary,
		})
	case model.WebhookPayloadFormatSlack:
		return formatSlackPayload(deliveryID, occurredAt, ev)
	case model.WebhookPayloadFormatFeishu:
		return formatFeishuPayload(deliveryID, occurredAt, ev)
	case model.WebhookPayloadFormatDingTalk:
		return formatDingTalkPayload(deliveryID, occurredAt, ev)
	default:
		return nil, fmt.Errorf("unsupported webhook payload format %q", format)
	}
}

func formatSlackPayload(deliveryID, occurredAt string, ev model.GovernanceWebhookEvent) ([]byte, error) {
	title := fmt.Sprintf("ControlHub: %s", ev.EventType)
	fallback := fmt.Sprintf("[ControlHub] %s (delivery %s)", ev.EventType, deliveryID)

	fields := []map[string]any{
		{"type": "mrkdwn", "text": fmt.Sprintf("*Event:*\n`%s`", ev.EventType)},
		{"type": "mrkdwn", "text": fmt.Sprintf("*Occurred At:*\n%s", occurredAt)},
	}
	if ev.ActorUserID != nil {
		fields = append(fields, map[string]any{
			"type": "mrkdwn",
			"text": fmt.Sprintf("*Actor User ID:*\n%d", *ev.ActorUserID),
		})
	}
	if ev.TargetResourceID != nil {
		fields = append(fields, map[string]any{
			"type": "mrkdwn",
			"text": fmt.Sprintf("*Target Resource ID:*\n%d", *ev.TargetResourceID),
		})
	}

	blocks := []map[string]any{
		{
			"type": "header",
			"text": map[string]any{
				"type": "plain_text",
				"text": title,
			},
		},
		{
			"type":   "section",
			"fields": fields,
		},
	}

	if lines := sortedSummaryLines(ev.Summary, "• `%s`: `%s`"); len(lines) > 0 {
		blocks = append(blocks, map[string]any{
			"type": "section",
			"text": map[string]any{
				"type": "mrkdwn",
				"text": "*Summary*\n" + strings.Join(lines, "\n"),
			},
		})
	}

	blocks = append(blocks, map[string]any{
		"type": "context",
		"elements": []map[string]any{
			{
				"type": "mrkdwn",
				"text": fmt.Sprintf("Delivery ID: `%s`", deliveryID),
			},
		},
	})

	return json.Marshal(map[string]any{
		"text":   fallback,
		"blocks": blocks,
	})
}

func formatFeishuPayload(deliveryID, occurredAt string, ev model.GovernanceWebhookEvent) ([]byte, error) {
	title := fmt.Sprintf("ControlHub: %s", ev.EventType)
	var mdLines []string
	mdLines = append(mdLines,
		fmt.Sprintf("**Event:** `%s`", ev.EventType),
		fmt.Sprintf("**Occurred At:** %s", occurredAt),
	)
	if ev.ActorUserID != nil {
		mdLines = append(mdLines, fmt.Sprintf("**Actor User ID:** %d", *ev.ActorUserID))
	}
	if ev.TargetResourceID != nil {
		mdLines = append(mdLines, fmt.Sprintf("**Target Resource ID:** %d", *ev.TargetResourceID))
	}
	if summaryLines := sortedSummaryLines(ev.Summary, "- **%s:** `%s`"); len(summaryLines) > 0 {
		mdLines = append(mdLines, "", "**Summary**", strings.Join(summaryLines, "\n"))
	}

	return json.Marshal(map[string]any{
		"msg_type": "interactive",
		"card": map[string]any{
			"config": map[string]any{
				"wide_screen_mode": true,
			},
			"header": map[string]any{
				"title": map[string]any{
					"tag":     "plain_text",
					"content": title,
				},
				"template": "blue",
			},
			"elements": []map[string]any{
				{
					"tag":     "markdown",
					"content": strings.Join(mdLines, "\n"),
				},
				{
					"tag": "note",
					"elements": []map[string]any{
						{
							"tag":     "plain_text",
							"content": fmt.Sprintf("Delivery ID: %s", deliveryID),
						},
					},
				},
			},
		},
	})
}

func formatDingTalkPayload(deliveryID, occurredAt string, ev model.GovernanceWebhookEvent) ([]byte, error) {
	title := fmt.Sprintf("ControlHub: %s", ev.EventType)
	var mdLines []string
	mdLines = append(mdLines,
		"### ControlHub Governance Event",
		"",
		fmt.Sprintf("- **Event:** `%s`", ev.EventType),
		fmt.Sprintf("- **Occurred At:** %s", occurredAt),
		fmt.Sprintf("- **Delivery ID:** `%s`", deliveryID),
	)
	if ev.ActorUserID != nil {
		mdLines = append(mdLines, fmt.Sprintf("- **Actor User ID:** %d", *ev.ActorUserID))
	}
	if ev.TargetResourceID != nil {
		mdLines = append(mdLines, fmt.Sprintf("- **Target Resource ID:** %d", *ev.TargetResourceID))
	}
	if summaryLines := sortedSummaryLines(ev.Summary, "- **%s:** `%s`"); len(summaryLines) > 0 {
		mdLines = append(mdLines, "", "#### Summary", "", strings.Join(summaryLines, "\n"))
	}

	return json.Marshal(map[string]any{
		"msgtype": "markdown",
		"markdown": map[string]any{
			"title": title,
			"text":  strings.Join(mdLines, "\n"),
		},
	})
}

func sortedSummaryLines(summary map[string]any, lineFmt string) []string {
	if len(summary) == 0 {
		return nil
	}
	keys := make([]string, 0, len(summary))
	for k := range summary {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		val := fmt.Sprintf("%v", summary[k])
		val = strings.ReplaceAll(val, "\r", " ")
		val = strings.ReplaceAll(val, "\n", " ")
		if len(val) > maxFormattedSummaryValueLen {
			val = val[:maxFormattedSummaryValueLen] + "..."
		}
		lines = append(lines, fmt.Sprintf(lineFmt, k, val))
	}
	return lines
}
