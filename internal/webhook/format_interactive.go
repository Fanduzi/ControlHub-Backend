package webhook

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

type interactiveApprovalMeta struct {
	Eligible      bool
	IsApproval    bool
	EntityType    string
	EntityID      uint64
	EntityVersion uint64
	StepOrder     int
	StageLabel    string
	TotalStages   int
	EntityKey     string
	ConsolePath   string
}

type approvalHighlight struct {
	Label string
	Value string
}

// resolveInteractiveApprovalMeta enforces ADR-7 at card-rendering time:
// interactive Approve/Reject buttons are rendered ONLY when:
//  1. EventType is an approval-request event (change.submitted,
//     runbook.approval_requested, query_access_request.submitted, or
//     data_export.submitted),
//  2. Summary["imApprovalEligible"] is explicitly true,
//  3. Summary["environmentTier"] is strictly staging, development, or test,
//  4. For change.submitted, Summary["riskLevel"] is strictly low or medium,
//  5. For query_access_request.submitted, kind is target_access,
//     export_exception, or disclosure_reveal, and
//  6. entityType + positive entityId are present.
//
// Production, global (empty tier), high/critical changes, freeze overrides, or
// any non-approval event ALWAYS resolve to Eligible=false (informational Console
// deep-link only).
func resolveInteractiveApprovalMeta(ev model.GovernanceWebhookEvent) interactiveApprovalMeta {
	isApproval := ev.EventType == model.WebhookEventChangeSubmitted ||
		ev.EventType == model.WebhookEventRunbookApprovalRequested ||
		ev.EventType == model.WebhookEventQueryAccessSubmitted ||
		ev.EventType == model.WebhookEventDataExportSubmitted
	entityVersion := summaryUint64(ev.Summary, "entityVersion")
	if entityVersion == 0 {
		entityVersion = summaryUint64(ev.Summary, "version")
	}
	meta := interactiveApprovalMeta{
		IsApproval:    isApproval,
		EntityType:    summaryString(ev.Summary, "entityType"),
		EntityID:      summaryUint64(ev.Summary, "entityId"),
		EntityVersion: entityVersion,
		StepOrder:     int(summaryUint64(ev.Summary, "stepOrder")),
		StageLabel:    summaryString(ev.Summary, "stageLabel"),
		TotalStages:   int(summaryUint64(ev.Summary, "totalStages")),
		EntityKey:     summaryString(ev.Summary, "entityKey"),
		ConsolePath:   summaryString(ev.Summary, "consolePath"),
	}
	if !isApproval {
		return meta
	}
	if meta.EntityType == "" {
		switch ev.EventType {
		case model.WebhookEventQueryAccessSubmitted:
			meta.EntityType = model.IMCallbackEntityQueryAccessRequest
		case model.WebhookEventDataExportSubmitted:
			meta.EntityType = model.IMCallbackEntityDataExportTicket
		}
	}
	if meta.EntityID == 0 {
		meta.EntityID = summaryUint64(ev.Summary, "requestId")
	}
	if meta.EntityID == 0 {
		meta.EntityID = summaryUint64(ev.Summary, "ticketId")
	}
	if meta.EntityKey == "" && meta.EntityID > 0 {
		switch meta.EntityType {
		case model.IMCallbackEntityDataExportTicket:
			meta.EntityKey = fmt.Sprintf("EXP-%06d", meta.EntityID)
		case model.IMCallbackEntityQueryAccessRequest:
			meta.EntityKey = fmt.Sprintf("QAR-%06d", meta.EntityID)
		case model.IMCallbackEntityChangeRequest:
			meta.EntityKey = fmt.Sprintf("CHG-%06d", meta.EntityID)
		case model.IMCallbackEntityRunbookExecution:
			meta.EntityKey = fmt.Sprintf("RBX-%06d", meta.EntityID)
		}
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
			if meta.EntityID > 0 {
				meta.ConsolePath = fmt.Sprintf("/query-access?requestId=%d", meta.EntityID)
			} else {
				meta.ConsolePath = "/query-access"
			}
		case model.IMCallbackEntityDataExportTicket:
			if meta.EntityID > 0 {
				meta.ConsolePath = fmt.Sprintf("/query/exports?ticketId=%d", meta.EntityID)
			} else {
				meta.ConsolePath = "/query/exports"
			}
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
		switch reqKind {
		case string(model.QueryAccessRequestKindTargetAccess),
			string(model.QueryAccessRequestKindExportException),
			string(model.QueryAccessRequestKindDisclosureReveal):
		default:
			return meta
		}
	}
	switch meta.EntityType {
	case model.IMCallbackEntityChangeRequest,
		model.IMCallbackEntityRunbookExecution,
		model.IMCallbackEntityQueryAccessRequest,
		model.IMCallbackEntityDataExportTicket:
	default:
		return meta
	}
	if meta.EntityID == 0 {
		return meta
	}
	meta.Eligible = true
	return meta
}

func normalizeConsoleOrigin(raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" {
		return ""
	}
	if strings.ContainsAny(value, " \t\r\n,#?") {
		return ""
	}
	u, err := url.Parse(value)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	hostname := strings.ToLower(u.Hostname())
	if hostname == "" {
		return ""
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return ""
	}
	if u.Path != "" && u.Path != "/" {
		return ""
	}

	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	host := hostname
	if port != "" {
		host = net.JoinHostPort(hostname, port)
	} else if strings.Contains(hostname, ":") {
		host = "[" + hostname + "]"
	}
	return scheme + "://" + host
}

func normalizeConsoleLocalPath(raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	if strings.ContainsAny(p, " \t\r\n\\") || strings.HasPrefix(p, "//") {
		return ""
	}
	if !strings.HasPrefix(p, "/") {
		if strings.Contains(p, "://") {
			return ""
		}
		p = "/" + p
	}
	parsed, err := url.Parse(p)
	if err != nil || parsed.Scheme != "" || parsed.Host != "" || parsed.User != nil {
		return ""
	}
	if strings.HasPrefix(parsed.Path, "//") {
		return ""
	}
	cleanPath := path.Clean(parsed.Path)
	if !strings.HasPrefix(cleanPath, "/") {
		cleanPath = "/" + cleanPath
	}
	var b strings.Builder
	b.WriteString(cleanPath)
	if parsed.RawQuery != "" {
		b.WriteByte('?')
		b.WriteString(parsed.RawQuery)
	}
	if parsed.Fragment != "" {
		b.WriteByte('#')
		b.WriteString(parsed.Fragment)
	}
	return b.String()
}

func buildConsoleLink(consoleOrigin, consolePath string) string {
	origin := normalizeConsoleOrigin(consoleOrigin)
	localPath := normalizeConsoleLocalPath(consolePath)
	if localPath == "" {
		return origin
	}
	if origin == "" {
		return localPath
	}
	return origin + localPath
}

func buildDingTalkActionURL(consoleOrigin, consolePath, action string) string {
	base := buildConsoleLink(consoleOrigin, consolePath)
	if base == "" {
		base = "/"
	}
	if action == "" {
		return base
	}
	return base + "#" + action
}

func extractApprovalCardHighlights(ev model.GovernanceWebhookEvent, meta interactiveApprovalMeta, opts FormatOptions) []approvalHighlight {
	var out []approvalHighlight
	add := func(label, val string) {
		val = strings.TrimSpace(val)
		if val == "" {
			return
		}
		out = append(out, approvalHighlight{
			Label: label,
			Value: truncateRunes(escapeMarkdownText(val), 120),
		})
	}
	switch meta.EntityType {
	case model.IMCallbackEntityDataExportTicket:
		if req := summaryString(ev.Summary, "requester"); req != "" {
			add("Requester", req)
		} else if uid := summaryUint64(ev.Summary, "requesterUserId"); uid > 0 {
			add("Requester", fmt.Sprintf("user#%d", uid))
		}
		add("Target", summaryString(ev.Summary, "targetName"))
		db := summaryString(ev.Summary, "databaseName")
		if sc := summaryString(ev.Summary, "schemaName"); sc != "" && db != "" {
			db = db + "." + sc
		}
		add("Database", db)
		if maxRows := summaryUint64(ev.Summary, "maxRows"); maxRows > 0 {
			add("Row Limit", strconv.FormatUint(maxRows, 10))
		}
		add("Masking", summaryString(ev.Summary, "maskingMode"))
		add("Reason", summaryString(ev.Summary, "reason"))
	case model.IMCallbackEntityQueryAccessRequest:
		kind := summaryString(ev.Summary, "kind")
		if kind == "" {
			kind = summaryString(ev.Summary, "requestKind")
		}
		add("Kind", kind)
		add("Target", summaryString(ev.Summary, "targetName"))
		if colPath := resolveRevealColumnPath(ev.Summary); colPath != "" {
			add("Column", colPath)
		} else {
			add("Database", summaryString(ev.Summary, "databaseName"))
		}
		if mins := summaryUint64(ev.Summary, "requestedDurationMinutes"); mins > 0 {
			add("Duration", fmt.Sprintf("%dm", mins))
		}
		if uid := summaryUint64(ev.Summary, "requesterUserId"); uid > 0 {
			add("Requester", fmt.Sprintf("user#%d", uid))
		}
		add("Reason", summaryString(ev.Summary, "reason"))
	}
	if meta.StepOrder > 0 {
		stageText := fmt.Sprintf("Stage %d", meta.StepOrder)
		if meta.TotalStages > 0 {
			stageText = fmt.Sprintf("Stage %d/%d", meta.StepOrder, meta.TotalStages)
		}
		if meta.StageLabel != "" {
			stageText += " - " + meta.StageLabel
		}
		add("Stage", stageText)
	}
	if link := buildConsoleLink(opts.ConsoleOrigin, meta.ConsolePath); link != "" {
		add("Console", link)
	}
	return out
}

func resolveRevealColumnPath(summary map[string]any) string {
	if p := summaryString(summary, "columnPath"); p != "" {
		return p
	}
	obj := summaryString(summary, "objectName")
	col := summaryString(summary, "columnName")
	if obj == "" && col == "" {
		return ""
	}
	parts := make([]string, 0, 3)
	if sc := summaryString(summary, "schemaName"); sc != "" {
		parts = append(parts, sc)
	} else if db := summaryString(summary, "databaseName"); db != "" {
		parts = append(parts, db)
	}
	if obj != "" {
		parts = append(parts, obj)
	}
	if col != "" {
		parts = append(parts, col)
	}
	return strings.Join(parts, ".")
}

func interactiveButtonValueJSON(entityType string, entityID, entityVersion uint64, stepOrder int, action string) string {
	payload := map[string]any{
		"entityType": entityType,
		"entityId":   entityID,
		"action":     action,
	}
	if entityVersion > 0 {
		payload["entityVersion"] = entityVersion
	}
	if stepOrder > 0 {
		payload["stepOrder"] = stepOrder
	}
	raw, _ := json.Marshal(payload)
	return string(raw)
}

func appendSlackInteractiveBlocks(blocks []map[string]any, ev model.GovernanceWebhookEvent, opts FormatOptions) []map[string]any {
	meta := resolveInteractiveApprovalMeta(ev)
	if !meta.IsApproval {
		return blocks
	}
	consoleLink := buildConsoleLink(opts.ConsoleOrigin, meta.ConsolePath)
	if highlights := extractApprovalCardHighlights(ev, meta, opts); len(highlights) > 0 {
		fields := make([]map[string]any, 0, len(highlights))
		for _, h := range highlights {
			if h.Label == "Console" {
				continue
			}
			fields = append(fields, map[string]any{
				"type": "mrkdwn",
				"text": fmt.Sprintf("*%s:*\n`%s`", h.Label, h.Value),
			})
		}
		if len(fields) > 0 {
			blocks = append(blocks, map[string]any{
				"type":   "section",
				"fields": fields,
			})
		}
	}
	if meta.Eligible {
		elements := []map[string]any{
			{
				"type":      "button",
				"action_id": "controlhub_approve",
				"style":     "primary",
				"text":      map[string]any{"type": "plain_text", "text": "Approve"},
				"value":     interactiveButtonValueJSON(meta.EntityType, meta.EntityID, meta.EntityVersion, meta.StepOrder, model.IMCallbackActionApprove),
			},
			{
				"type":      "button",
				"action_id": "controlhub_reject",
				"style":     "danger",
				"text":      map[string]any{"type": "plain_text", "text": "Reject"},
				"value":     interactiveButtonValueJSON(meta.EntityType, meta.EntityID, meta.EntityVersion, meta.StepOrder, model.IMCallbackActionReject),
			},
		}
		if opts.ConsoleOrigin != "" && consoleLink != "" {
			elements = append(elements, map[string]any{
				"type":      "button",
				"action_id": "controlhub_open_console",
				"text":      map[string]any{"type": "plain_text", "text": "Open Console"},
				"url":       consoleLink,
			})
		}
		blocks = append(blocks, map[string]any{
			"type":     "actions",
			"elements": elements,
		})
		return blocks
	}
	blocks = append(blocks, map[string]any{
		"type": "section",
		"text": map[string]any{
			"type": "mrkdwn",
			"text": fmt.Sprintf("Console approval with MFA is required: `%s`", escapeMarkdownText(consoleLink)),
		},
	})
	return blocks
}

func appendFeishuInteractiveElements(elements []map[string]any, ev model.GovernanceWebhookEvent, opts FormatOptions) []map[string]any {
	meta := resolveInteractiveApprovalMeta(ev)
	if !meta.IsApproval {
		return elements
	}
	consoleLink := buildConsoleLink(opts.ConsoleOrigin, meta.ConsolePath)
	if highlights := extractApprovalCardHighlights(ev, meta, opts); len(highlights) > 0 {
		var lines []string
		for _, h := range highlights {
			lines = append(lines, fmt.Sprintf("- **%s:** `%s`", h.Label, h.Value))
		}
		elements = append(elements, map[string]any{
			"tag":     "markdown",
			"content": strings.Join(lines, "\n"),
		})
	}
	if meta.Eligible {
		feishuValue := func(action string) map[string]any {
			v := map[string]any{
				"entityType": meta.EntityType,
				"entityId":   meta.EntityID,
				"action":     action,
			}
			if meta.EntityVersion > 0 {
				v["entityVersion"] = meta.EntityVersion
			}
			if meta.StepOrder > 0 {
				v["stepOrder"] = meta.StepOrder
			}
			return v
		}
		actions := []map[string]any{
			{
				"tag":   "button",
				"type":  "primary",
				"text":  map[string]any{"tag": "plain_text", "content": "Approve"},
				"value": feishuValue(model.IMCallbackActionApprove),
			},
			{
				"tag":   "button",
				"type":  "danger",
				"text":  map[string]any{"tag": "plain_text", "content": "Reject"},
				"value": feishuValue(model.IMCallbackActionReject),
			},
		}
		if opts.ConsoleOrigin != "" && consoleLink != "" {
			actions = append(actions, map[string]any{
				"tag":  "button",
				"type": "default",
				"text": map[string]any{"tag": "plain_text", "content": "Open Console"},
				"url":  consoleLink,
			})
		}
		elements = append(elements, map[string]any{
			"tag":     "action",
			"actions": actions,
		})
		return elements
	}
	elements = append(elements, map[string]any{
		"tag":     "markdown",
		"content": fmt.Sprintf("**Review in ControlHub Console (MFA required):** `%s`", escapeMarkdownText(consoleLink)),
	})
	return elements
}

func formatWeComInteractivePayload(deliveryID, occurredAt string, ev model.GovernanceWebhookEvent, opts FormatOptions) ([]byte, bool, error) {
	meta := resolveInteractiveApprovalMeta(ev)
	if !meta.Eligible {
		return nil, false, nil
	}
	subTitle := fmt.Sprintf("Event: %s | Occurred: %s | Delivery: %s", ev.EventType, occurredAt, deliveryID)
	wecomActionKey := func(action string) string {
		if meta.StepOrder > 0 {
			ver := meta.EntityVersion
			if ver == 0 {
				ver = 1
			}
			return fmt.Sprintf("ch:%s:%d:%d:%d:%s", meta.EntityType, meta.EntityID, ver, meta.StepOrder, action)
		}
		if meta.EntityVersion > 0 {
			return fmt.Sprintf("ch:%s:%d:%d:%s", meta.EntityType, meta.EntityID, meta.EntityVersion, action)
		}
		return fmt.Sprintf("ch:%s:%d:%s", meta.EntityType, meta.EntityID, action)
	}
	card := map[string]any{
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
				"key":   wecomActionKey(model.IMCallbackActionApprove),
			},
			{
				"text":  "Reject",
				"style": 3,
				"key":   wecomActionKey(model.IMCallbackActionReject),
			},
		},
	}
	if highlights := extractApprovalCardHighlights(ev, meta, opts); len(highlights) > 0 {
		hList := make([]map[string]any, 0, min(len(highlights), 6))
		for _, h := range highlights {
			if len(hList) >= 6 {
				break
			}
			hList = append(hList, map[string]any{
				"keyname": truncateRunes(h.Label, 16),
				"value":   truncateRunes(h.Value, 64),
			})
		}
		if len(hList) > 0 {
			card["horizontal_content_list"] = hList
		}
	}
	if consoleLink := buildConsoleLink(opts.ConsoleOrigin, meta.ConsolePath); opts.ConsoleOrigin != "" && consoleLink != "" {
		card["jump_list"] = []map[string]any{
			{
				"type":  1,
				"title": "Open in ControlHub Console",
				"url":   consoleLink,
			},
		}
	}
	payload, err := json.Marshal(map[string]any{
		"msgtype":       "template_card",
		"template_card": card,
	})
	return payload, true, err
}

func formatDingTalkInteractivePayload(deliveryID, occurredAt string, ev model.GovernanceWebhookEvent, mdText string, opts FormatOptions) ([]byte, bool, error) {
	meta := resolveInteractiveApprovalMeta(ev)
	if !meta.Eligible {
		return nil, false, nil
	}
	title := fmt.Sprintf("ControlHub: %s", ev.EventType)
	if consoleLink := buildConsoleLink(opts.ConsoleOrigin, meta.ConsolePath); consoleLink != "" {
		mdText = mdText + fmt.Sprintf("\n- **Console:** `%s`", escapeMarkdownText(consoleLink))
	}
	payload, err := json.Marshal(map[string]any{
		"msgtype": "actionCard",
		"actionCard": map[string]any{
			"title":          title,
			"text":           mdText,
			"btnOrientation": "1",
			"btns": []map[string]any{
				{
					"title":     "Approve",
					"actionURL": buildDingTalkActionURL(opts.ConsoleOrigin, meta.ConsolePath, model.IMCallbackActionApprove),
				},
				{
					"title":     "Reject",
					"actionURL": buildDingTalkActionURL(opts.ConsoleOrigin, meta.ConsolePath, model.IMCallbackActionReject),
				},
			},
		},
	})
	return payload, true, err
}

func appendConsoleApprovalGuidanceLine(lines []string, ev model.GovernanceWebhookEvent, opts FormatOptions) []string {
	meta := resolveInteractiveApprovalMeta(ev)
	if !meta.IsApproval || meta.Eligible {
		return lines
	}
	consoleLink := buildConsoleLink(opts.ConsoleOrigin, meta.ConsolePath)
	return append(lines, fmt.Sprintf("- **Console Review (MFA required):** `%s`", escapeMarkdownText(consoleLink)))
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
