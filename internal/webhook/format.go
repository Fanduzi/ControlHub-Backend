package webhook

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

const (
	maxFormattedSummaryValueRunes = 256
	maxWeComMarkdownBytes         = 4096
)

// FormatOptions customizes outbound webhook card formatting (e.g. live Console
// origin used to build absolute deep-links for IM approval and digest cards).
type FormatOptions struct {
	ConsoleOrigin string
}

// FormatPayload renders a sanitized governance event into the requested
// outbound webhook payload format (controlhub, slack, feishu, dingtalk, or wecom).
// Empty format defaults to "controlhub" for full backward compatibility.
// Signing secrets, DSNs, and tokens must never appear in the formatted output.
func FormatPayload(format, deliveryID string, ev model.GovernanceWebhookEvent) ([]byte, error) {
	return FormatPayloadWithOptions(format, deliveryID, ev, FormatOptions{})
}

// FormatPayloadWithOptions renders a sanitized governance event using explicit
// formatting options such as the configured Console origin for live deep-links.
func FormatPayloadWithOptions(format, deliveryID string, ev model.GovernanceWebhookEvent, opts FormatOptions) ([]byte, error) {
	normalized := strings.TrimSpace(strings.ToLower(format))
	if normalized == "" {
		normalized = model.WebhookPayloadFormatControlHub
	}
	occurredAt := ev.OccurredAt.UTC().Format(time.RFC3339)
	opts.ConsoleOrigin = normalizeConsoleOrigin(opts.ConsoleOrigin)

	if ev.EventType == model.WebhookEventDBHealthDigest && normalized != model.WebhookPayloadFormatControlHub {
		return formatDBHealthDigestPayload(normalized, deliveryID, occurredAt, ev, opts)
	}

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
		return formatSlackPayload(deliveryID, occurredAt, ev, opts)
	case model.WebhookPayloadFormatFeishu:
		return formatFeishuPayload(deliveryID, occurredAt, ev, opts)
	case model.WebhookPayloadFormatDingTalk:
		return formatDingTalkPayload(deliveryID, occurredAt, ev, opts)
	case model.WebhookPayloadFormatWeCom:
		return formatWeComPayload(deliveryID, occurredAt, ev, opts)
	default:
		return nil, fmt.Errorf("unsupported webhook payload format %q", format)
	}
}

func formatSlackPayload(deliveryID, occurredAt string, ev model.GovernanceWebhookEvent, opts FormatOptions) ([]byte, error) {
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
	blocks = appendSlackInteractiveBlocks(blocks, ev, opts)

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

func formatFeishuPayload(deliveryID, occurredAt string, ev model.GovernanceWebhookEvent, opts FormatOptions) ([]byte, error) {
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

	elements := []map[string]any{
		{
			"tag":     "markdown",
			"content": strings.Join(mdLines, "\n"),
		},
	}
	elements = appendFeishuInteractiveElements(elements, ev, opts)
	elements = append(elements, map[string]any{
		"tag": "note",
		"elements": []map[string]any{
			{
				"tag":     "plain_text",
				"content": fmt.Sprintf("Delivery ID: %s", deliveryID),
			},
		},
	})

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
			"elements": elements,
		},
	})
}

func formatDingTalkPayload(deliveryID, occurredAt string, ev model.GovernanceWebhookEvent, opts FormatOptions) ([]byte, error) {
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
	mdLines = appendConsoleApprovalGuidanceLine(mdLines, ev, opts)
	mdText := strings.Join(mdLines, "\n")
	if payload, ok, err := formatDingTalkInteractivePayload(deliveryID, occurredAt, ev, mdText, opts); ok {
		return payload, err
	}

	return json.Marshal(map[string]any{
		"msgtype": "markdown",
		"markdown": map[string]any{
			"title": title,
			"text":  mdText,
		},
	})
}

func formatWeComPayload(deliveryID, occurredAt string, ev model.GovernanceWebhookEvent, opts FormatOptions) ([]byte, error) {
	if payload, ok, err := formatWeComInteractivePayload(deliveryID, occurredAt, ev, opts); ok {
		return payload, err
	}
	var mdLines []string
	mdLines = append(mdLines,
		"### ControlHub Governance Event",
		fmt.Sprintf("> **Event:** `%s`", escapeMarkdownText(ev.EventType)),
		fmt.Sprintf("> **Occurred At:** %s", escapeMarkdownText(occurredAt)),
		fmt.Sprintf("> **Delivery ID:** `%s`", escapeMarkdownText(deliveryID)),
	)
	if ev.ActorUserID != nil {
		mdLines = append(mdLines, fmt.Sprintf("> **Actor User ID:** %d", *ev.ActorUserID))
	}
	if ev.TargetResourceID != nil {
		mdLines = append(mdLines, fmt.Sprintf("> **Target Resource ID:** %d", *ev.TargetResourceID))
	}
	if summaryLines := sortedSummaryLines(ev.Summary, "- **%s:** `%s`"); len(summaryLines) > 0 {
		mdLines = append(mdLines, "", "**Summary**", strings.Join(summaryLines, "\n"))
	}
	mdLines = appendConsoleApprovalGuidanceLine(mdLines, ev, opts)

	content := truncateUTF8Bytes(strings.Join(mdLines, "\n"), maxWeComMarkdownBytes)
	return json.Marshal(map[string]any{
		"msgtype": "markdown",
		"markdown": map[string]any{
			"content": content,
		},
	})
}

func formatDBHealthDigestPayload(format, deliveryID, occurredAt string, ev model.GovernanceWebhookEvent, opts FormatOptions) ([]byte, error) {
	data := parseDigestSummaryForWebhook(ev.Summary)
	consolePath := summaryString(ev.Summary, "consolePath")
	if consolePath == "" {
		consolePath = "/schedules"
	}
	consoleLink := buildConsoleLink(opts.ConsoleOrigin, consolePath)
	title := "ControlHub: Daily Database Health Digest"
	if data.JobName != "" {
		title = fmt.Sprintf("ControlHub DB Health Digest: %s", truncateRunes(data.JobName, 64))
	}

	mdBody := strings.TrimSpace(data.MarkdownPreview)
	if mdBody == "" {
		mdBody = buildFallbackDigestMarkdown(data, occurredAt)
	}

	switch format {
	case model.WebhookPayloadFormatSlack:
		fallback := fmt.Sprintf("[ControlHub] Daily DB Health Digest (healthy=%d, warning=%d, critical=%d, unreachable=%d, openIncidents=%d)",
			data.Healthy, data.Warning, data.Critical, data.Unreachable, data.OpenIncidents)
		blocks := []map[string]any{
			{
				"type": "header",
				"text": map[string]any{
					"type": "plain_text",
					"text": truncateRunes(title, 140),
				},
			},
			{
				"type": "section",
				"fields": []map[string]any{
					{"type": "mrkdwn", "text": fmt.Sprintf("*Fleet Health:*\nHealthy `%d` | Warn `%d` | Critical `%d` | Unreachable `%d`", data.Healthy, data.Warning, data.Critical, data.Unreachable)},
					{"type": "mrkdwn", "text": fmt.Sprintf("*Open DB Incidents:*\n`%d`", data.OpenIncidents)},
					{"type": "mrkdwn", "text": fmt.Sprintf("*Pending Approvals:*\nChanges `%d` | Exports `%d` | Access `%d`", data.PendingChanges, data.PendingExports, data.PendingAccess)},
					{"type": "mrkdwn", "text": fmt.Sprintf("*Generated At:*\n%s", occurredAt)},
				},
			},
		}
		if len(data.DegradedLines) > 0 {
			blocks = append(blocks, map[string]any{
				"type": "section",
				"text": map[string]any{
					"type": "mrkdwn",
					"text": "*Top Degraded Targets*\n" + strings.Join(data.DegradedLines, "\n"),
				},
			})
		}
		if len(data.SlowQueryLines) > 0 {
			blocks = append(blocks, map[string]any{
				"type": "section",
				"text": map[string]any{
					"type": "mrkdwn",
					"text": "*Top Slow Queries*\n" + strings.Join(data.SlowQueryLines, "\n"),
				},
			})
		}
		if consoleLink != "" {
			blocks = append(blocks, map[string]any{
				"type": "section",
				"text": map[string]any{
					"type": "mrkdwn",
					"text": fmt.Sprintf("Console: `%s`", escapeMarkdownText(consoleLink)),
				},
			})
		}
		blocks = append(blocks, map[string]any{
			"type": "context",
			"elements": []map[string]any{
				{"type": "mrkdwn", "text": fmt.Sprintf("Event: `%s` | Delivery ID: `%s`", ev.EventType, deliveryID)},
			},
		})
		return json.Marshal(map[string]any{
			"text":   fallback,
			"blocks": blocks,
		})

	case model.WebhookPayloadFormatFeishu:
		templateColor := "green"
		if data.Critical > 0 || data.Unreachable > 0 {
			templateColor = "red"
		} else if data.Warning > 0 || data.OpenIncidents > 0 {
			templateColor = "orange"
		}
		elements := []map[string]any{
			{
				"tag":     "markdown",
				"content": truncateRunes(mdBody, 3500),
			},
		}
		if opts.ConsoleOrigin != "" {
			elements = append(elements, map[string]any{
				"tag": "action",
				"actions": []map[string]any{
					{
						"tag":  "button",
						"type": "primary",
						"text": map[string]any{"tag": "plain_text", "content": "Open ControlHub Console"},
						"url":  consoleLink,
					},
				},
			})
		}
		elements = append(elements, map[string]any{
			"tag": "note",
			"elements": []map[string]any{
				{"tag": "plain_text", "content": fmt.Sprintf("Generated: %s | Delivery ID: %s", occurredAt, deliveryID)},
			},
		})
		return json.Marshal(map[string]any{
			"msg_type": "interactive",
			"card": map[string]any{
				"config": map[string]any{"wide_screen_mode": true},
				"header": map[string]any{
					"title":    map[string]any{"tag": "plain_text", "content": truncateRunes(title, 120)},
					"template": templateColor,
				},
				"elements": elements,
			},
		})

	case model.WebhookPayloadFormatDingTalk:
		fullMD := mdBody + fmt.Sprintf("\n\n- **Delivery ID:** `%s`", deliveryID)
		if opts.ConsoleOrigin != "" {
			return json.Marshal(map[string]any{
				"msgtype": "actionCard",
				"actionCard": map[string]any{
					"title":          truncateRunes(title, 120),
					"text":           fullMD,
					"singleTitle":    "Open ControlHub Console",
					"singleURL":      consoleLink,
					"btnOrientation": "0",
				},
			})
		}
		return json.Marshal(map[string]any{
			"msgtype": "markdown",
			"markdown": map[string]any{
				"title": truncateRunes(title, 120),
				"text":  fullMD,
			},
		})

	case model.WebhookPayloadFormatWeCom:
		content := mdBody
		if consoleLink != "" {
			content += fmt.Sprintf("\n> Console: `%s`", escapeMarkdownText(consoleLink))
		}
		content += fmt.Sprintf("\n> Delivery ID: `%s`", escapeMarkdownText(deliveryID))
		return json.Marshal(map[string]any{
			"msgtype": "markdown",
			"markdown": map[string]any{
				"content": truncateUTF8Bytes(content, maxWeComMarkdownBytes),
			},
		})

	default:
		return nil, fmt.Errorf("unsupported webhook payload format %q", format)
	}
}

type digestRenderData struct {
	JobName         string
	Healthy         int
	Warning         int
	Critical        int
	Unreachable     int
	TotalTargets    int
	OpenIncidents   int
	PendingChanges  int
	PendingExports  int
	PendingAccess   int
	PendingReveals  int
	DegradedLines   []string
	SlowQueryLines  []string
	MarkdownPreview string
}

func parseDigestSummaryForWebhook(summary map[string]any) digestRenderData {
	var out digestRenderData
	if len(summary) == 0 {
		return out
	}
	out.JobName = summaryString(summary, "jobName")
	out.MarkdownPreview = summaryString(summary, "markdownPreview")
	out.OpenIncidents = int(summaryUint64(summary, "openIncidentsCount"))

	if rawFH, ok := summary["fleetHealth"]; ok && rawFH != nil {
		if m := toStringAnyMap(rawFH); m != nil {
			out.TotalTargets = int(summaryUint64(m, "totalTargets"))
			out.Healthy = int(summaryUint64(m, "healthyCount"))
			out.Warning = int(summaryUint64(m, "warningCount"))
			out.Critical = int(summaryUint64(m, "criticalCount"))
			out.Unreachable = int(summaryUint64(m, "unreachableCount"))
		}
	}
	if rawPA, ok := summary["pendingApprovals"]; ok && rawPA != nil {
		if m := toStringAnyMap(rawPA); m != nil {
			out.PendingChanges = int(summaryUint64(m, "pendingChanges"))
			out.PendingExports = int(summaryUint64(m, "pendingDataExports"))
			out.PendingAccess = int(summaryUint64(m, "pendingQueryAccessRequests"))
			out.PendingReveals = int(summaryUint64(m, "pendingDisclosureReveals"))
		}
	}
	if rawDeg, ok := summary["topDegradedTargets"]; ok && rawDeg != nil {
		for _, item := range toMapSlice(rawDeg) {
			name := escapeMarkdownText(summaryString(item, "displayName"))
			status := escapeMarkdownText(summaryString(item, "status"))
			engine := escapeMarkdownText(summaryString(item, "engine"))
			var signals []string
			if v, ok := item["replicationLagMs"]; ok && v != nil {
				signals = append(signals, fmt.Sprintf("lag=%vms", v))
			}
			if v, ok := item["maxLockWaitMs"]; ok && v != nil {
				signals = append(signals, fmt.Sprintf("lockWait=%vms", v))
			}
			if v, ok := item["pgXidFreezeRatioPct"]; ok && v != nil {
				signals = append(signals, fmt.Sprintf("xid=%v%%", v))
			}
			if v, ok := item["deadlockDelta"]; ok && v != nil {
				signals = append(signals, fmt.Sprintf("deadlocks=%v", v))
			}
			line := fmt.Sprintf("• `%s` (%s, *%s*)", name, engine, status)
			if len(signals) > 0 {
				line += " — " + strings.Join(signals, ", ")
			}
			out.DegradedLines = append(out.DegradedLines, line)
		}
	}
	if rawSQ, ok := summary["topSlowQueries"]; ok && rawSQ != nil {
		for _, item := range toMapSlice(rawSQ) {
			name := escapeMarkdownText(summaryString(item, "displayName"))
			digest := escapeMarkdownText(truncateRunes(summaryString(item, "digest"), 16))
			totalMs := item["totalLatencyMs"]
			countStar := item["countStar"]
			if deltaMs, hasDelta := item["deltaTotalLatencyMs"]; hasDelta && deltaMs != nil {
				out.SlowQueryLines = append(out.SlowQueryLines, fmt.Sprintf("• `%s` digest `%s` — windowDelta=+%vms, cumulative=%vms, calls=%v", name, digest, deltaMs, totalMs, countStar))
			} else {
				out.SlowQueryLines = append(out.SlowQueryLines, fmt.Sprintf("• `%s` digest `%s` — cumulative=%vms (baseline), calls=%v", name, digest, totalMs, countStar))
			}
		}
	}
	return out
}

func toStringAnyMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

func toMapSlice(v any) []map[string]any {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var out []map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

func buildFallbackDigestMarkdown(d digestRenderData, occurredAt string) string {
	lines := []string{
		"### ControlHub Daily Database Health Digest",
		"",
		fmt.Sprintf("- **Generated At:** %s", occurredAt),
		fmt.Sprintf("- **Fleet Health:** %d healthy / %d warning / %d critical / %d unreachable (total %d)",
			d.Healthy, d.Warning, d.Critical, d.Unreachable, d.TotalTargets),
		fmt.Sprintf("- **Open DB Incidents:** %d", d.OpenIncidents),
		fmt.Sprintf("- **Pending Approvals:** %d changes, %d data exports, %d query access (%d reveal)",
			d.PendingChanges, d.PendingExports, d.PendingAccess, d.PendingReveals),
	}
	if len(d.DegradedLines) > 0 {
		lines = append(lines, "", "**Top Degraded Targets**")
		lines = append(lines, d.DegradedLines...)
	}
	if len(d.SlowQueryLines) > 0 {
		lines = append(lines, "", "**Top Slow Queries**")
		lines = append(lines, d.SlowQueryLines...)
	}
	return strings.Join(lines, "\n")
}

var markdownMetaReplacer = strings.NewReplacer(
	"`", "'",
	"[", "\\[",
	"]", "\\]",
	"<", "&lt;",
	">", "&gt;",
)

func escapeMarkdownText(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return markdownMetaReplacer.Replace(s)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= maxRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	b.WriteString("...")
	return b.String()
}

// truncateUTF8Bytes caps s to at most maxBytes valid UTF-8 bytes (preserving
// multi-byte CJK runes without splitting code points).
func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return ellipsis[:maxBytes]
	}
	limit := maxBytes - len(ellipsis)
	cut := 0
	for i := range s {
		if i > limit {
			break
		}
		cut = i
	}
	return s[:cut] + ellipsis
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
		safeKey := escapeMarkdownText(k)
		val := fmt.Sprintf("%v", summary[k])
		val = escapeMarkdownText(val)
		val = truncateRunes(val, maxFormattedSummaryValueRunes)
		lines = append(lines, fmt.Sprintf(lineFmt, safeKey, val))
	}
	return lines
}
