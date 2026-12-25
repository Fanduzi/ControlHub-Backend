package webhook

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func TestFormatInteractiveCards_NonProdEligibleVsProductionInformational(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	formats := []string{
		model.WebhookPayloadFormatSlack,
		model.WebhookPayloadFormatFeishu,
		model.WebhookPayloadFormatWeCom,
		model.WebhookPayloadFormatDingTalk,
	}

	eligibleChange := model.GovernanceWebhookEvent{
		EventType:  model.WebhookEventChangeSubmitted,
		OccurredAt: now,
		Summary: map[string]any{
			"entityType":         model.IMCallbackEntityChangeRequest,
			"entityId":           uint64(42),
			"entityKey":          "CHG-000042",
			"title":              "Staging Config Rollout",
			"status":             model.ChangeStatusPendingApproval,
			"riskLevel":          model.ChangeRiskLow,
			"environmentTier":    model.EnvironmentTierStaging,
			"imApprovalEligible": true,
			"consolePath":        "/changes/42",
		},
	}

	for _, format := range formats {
		raw, err := FormatPayload(format, "dlv_elig_1", eligibleChange)
		if err != nil {
			t.Fatalf("FormatPayload(%s) eligible: %v", format, err)
		}
		text := string(raw)
		if !strings.Contains(text, "Approve") || !strings.Contains(text, "Reject") {
			t.Fatalf("format %s eligible staging low-risk change missing Approve/Reject buttons: %s", format, text)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("format %s invalid json: %v", format, err)
		}
		if format == model.WebhookPayloadFormatWeCom && obj["msgtype"] != "template_card" {
			t.Fatalf("wecom eligible card msgtype = %v, want template_card", obj["msgtype"])
		}
		if format == model.WebhookPayloadFormatDingTalk && obj["msgtype"] != "actionCard" {
			t.Fatalf("dingtalk eligible card msgtype = %v, want actionCard", obj["msgtype"])
		}
	}

	// v1.23.0 multi-stage card carries stepOrder, entityVersion, and stage highlight (WeCom 6-part key).
	multiStageChange := model.GovernanceWebhookEvent{
		EventType:  model.WebhookEventChangeSubmitted,
		OccurredAt: now,
		Summary: map[string]any{
			"entityType":         model.IMCallbackEntityChangeRequest,
			"entityId":           uint64(42),
			"entityKey":          "CHG-000042",
			"entityVersion":      uint64(3),
			"stepOrder":          2,
			"stageLabel":         "DBA Sign-Off",
			"totalStages":        2,
			"title":              "Staging Config Rollout",
			"status":             model.ChangeStatusPendingApproval,
			"riskLevel":          model.ChangeRiskLow,
			"environmentTier":    model.EnvironmentTierStaging,
			"imApprovalEligible": true,
			"consolePath":        "/changes/42",
		},
	}
	wecomRaw, err := FormatPayload(model.WebhookPayloadFormatWeCom, "dlv_stage_2", multiStageChange)
	if err != nil {
		t.Fatalf("FormatPayload(wecom multi-stage): %v", err)
	}
	if !strings.Contains(string(wecomRaw), "ch:change_request:42:3:2:approve") || !strings.Contains(string(wecomRaw), "Stage 2/2 - DBA Sign-Off") {
		t.Fatalf("wecom multi-stage card missing 6-part key or stage highlight: %s", string(wecomRaw))
	}
	slackRaw, err := FormatPayload(model.WebhookPayloadFormatSlack, "dlv_stage_2", multiStageChange)
	if err != nil {
		t.Fatalf("FormatPayload(slack multi-stage): %v", err)
	}
	if !strings.Contains(string(slackRaw), `\"stepOrder\":2`) || !strings.Contains(string(slackRaw), "Stage 2/2 - DBA Sign-Off") {
		t.Fatalf("slack multi-stage card missing stepOrder or stage highlight: %s", string(slackRaw))
	}

	// Production, global (empty tier), high-risk, and even spoofed imApprovalEligible=true on production
	// MUST NEVER render Approve/Reject interactive buttons (ADR-7 / [W2-P0-4]).
	ineligibleCases := []struct {
		name string
		ev   model.GovernanceWebhookEvent
	}{
		{
			name: "production change even if flag spoofed true",
			ev: model.GovernanceWebhookEvent{
				EventType:  model.WebhookEventChangeSubmitted,
				OccurredAt: now,
				Summary: map[string]any{
					"entityType":         model.IMCallbackEntityChangeRequest,
					"entityId":           uint64(99),
					"entityKey":          "CHG-000099",
					"riskLevel":          model.ChangeRiskLow,
					"environmentTier":    model.EnvironmentTierProduction,
					"imApprovalEligible": true,
					"consolePath":        "/changes/99",
				},
			},
		},
		{
			name: "global change with empty tier",
			ev: model.GovernanceWebhookEvent{
				EventType:  model.WebhookEventChangeSubmitted,
				OccurredAt: now,
				Summary: map[string]any{
					"entityType":         model.IMCallbackEntityChangeRequest,
					"entityId":           uint64(100),
					"entityKey":          "CHG-000100",
					"riskLevel":          model.ChangeRiskLow,
					"imApprovalEligible": true,
					"consolePath":        "/changes/100",
				},
			},
		},
		{
			name: "staging high-risk change",
			ev: model.GovernanceWebhookEvent{
				EventType:  model.WebhookEventChangeSubmitted,
				OccurredAt: now,
				Summary: map[string]any{
					"entityType":         model.IMCallbackEntityChangeRequest,
					"entityId":           uint64(101),
					"entityKey":          "CHG-000101",
					"riskLevel":          model.ChangeRiskHigh,
					"environmentTier":    model.EnvironmentTierStaging,
					"imApprovalEligible": true,
					"consolePath":        "/changes/101",
				},
			},
		},
		{
			name: "production runbook approval requested",
			ev: model.GovernanceWebhookEvent{
				EventType:  model.WebhookEventRunbookApprovalRequested,
				OccurredAt: now,
				Summary: map[string]any{
					"entityType":         model.IMCallbackEntityRunbookExecution,
					"entityId":           uint64(7),
					"entityKey":          "RBX-000007",
					"environmentTier":    model.EnvironmentTierProduction,
					"imApprovalEligible": false,
					"consolePath":        "/runbooks",
				},
			},
		},
		{
			name: "staging change with freezeOverride=true (P2-1)",
			ev: model.GovernanceWebhookEvent{
				EventType:  model.WebhookEventChangeSubmitted,
				OccurredAt: now,
				Summary: map[string]any{
					"entityType":         model.IMCallbackEntityChangeRequest,
					"entityId":           uint64(102),
					"entityKey":          "CHG-000102",
					"riskLevel":          model.ChangeRiskLow,
					"environmentTier":    model.EnvironmentTierStaging,
					"imApprovalEligible": true,
					"freezeOverride":     true,
					"consolePath":        "/changes/102",
				},
			},
		},
		{
			name: "production export_exception query access request",
			ev: model.GovernanceWebhookEvent{
				EventType:  model.WebhookEventQueryAccessSubmitted,
				OccurredAt: now,
				Summary: map[string]any{
					"entityType":         model.IMCallbackEntityQueryAccessRequest,
					"entityId":           uint64(103),
					"kind":               string(model.QueryAccessRequestKindExportException),
					"environmentTier":    model.EnvironmentTierProduction,
					"imApprovalEligible": true,
					"consolePath":        "/query-access?requestId=103",
				},
			},
		},
		{
			name: "production disclosure_reveal query access request",
			ev: model.GovernanceWebhookEvent{
				EventType:  model.WebhookEventQueryAccessSubmitted,
				OccurredAt: now,
				Summary: map[string]any{
					"entityType":               model.IMCallbackEntityQueryAccessRequest,
					"entityId":                 uint64(104),
					"kind":                     string(model.QueryAccessRequestKindDisclosureReveal),
					"environmentTier":          model.EnvironmentTierProduction,
					"imApprovalEligible":       true,
					"columnPath":               "shop.customers.email",
					"requestedDurationMinutes": 30,
					"consolePath":              "/query-access?requestId=104",
				},
			},
		},
		{
			name: "production data_export_ticket even if flag spoofed true",
			ev: model.GovernanceWebhookEvent{
				EventType:  model.WebhookEventDataExportSubmitted,
				OccurredAt: now,
				Summary: map[string]any{
					"entityType":         model.IMCallbackEntityDataExportTicket,
					"entityId":           uint64(105),
					"entityKey":          "EXP-000105",
					"environmentTier":    model.EnvironmentTierProduction,
					"imApprovalEligible": true,
					"consolePath":        "/query/exports?ticketId=105",
				},
			},
		},
	}

	for _, tc := range ineligibleCases {
		for _, format := range formats {
			raw, err := FormatPayload(format, "dlv_inelig_1", tc.ev)
			if err != nil {
				t.Fatalf("%s format %s: %v", tc.name, format, err)
			}
			text := string(raw)
			if strings.Contains(text, `"action_id":"controlhub_approve"`) ||
				strings.Contains(text, `"button_list"`) ||
				strings.Contains(text, `"actionCard"`) ||
				strings.Contains(text, `"tag":"action"`) {
				t.Fatalf("%s format %s rendered forbidden interactive approval buttons: %s", tc.name, format, text)
			}
			if !strings.Contains(text, "MFA") {
				t.Fatalf("%s format %s missing Console MFA deep-link guidance: %s", tc.name, format, text)
			}
		}
	}
}

func TestFormatInteractiveCards_V1180DataExportRevealAndConsoleURLs(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	opts := FormatOptions{ConsoleOrigin: "https://console.controlhub.example/"}
	formats := []string{
		model.WebhookPayloadFormatSlack,
		model.WebhookPayloadFormatFeishu,
		model.WebhookPayloadFormatWeCom,
		model.WebhookPayloadFormatDingTalk,
	}

	cases := []struct {
		name            string
		ev              model.GovernanceWebhookEvent
		wantConsoleLink string
		wantSnippets    []string
	}{
		{
			name: "staging data_export_ticket",
			ev: model.GovernanceWebhookEvent{
				EventType:  model.WebhookEventDataExportSubmitted,
				OccurredAt: now,
				Summary: map[string]any{
					"entityType":         model.IMCallbackEntityDataExportTicket,
					"entityId":           uint64(55),
					"entityKey":          "EXP-000055",
					"requester":          "alice",
					"targetName":         "orders-stg-mysql",
					"databaseName":       "orders",
					"maxRows":            uint64(5000),
					"maskingMode":        "masked",
					"reason":             "Monthly reconciliation export",
					"environmentTier":    model.EnvironmentTierStaging,
					"imApprovalEligible": true,
					"consolePath":        "/query/exports?ticketId=55",
				},
			},
			wantConsoleLink: "https://console.controlhub.example/query/exports?ticketId=55",
			wantSnippets:    []string{"alice", "orders-stg-mysql", "5000", "masked", "data_export_ticket"},
		},
		{
			name: "staging disclosure_reveal query_access_request",
			ev: model.GovernanceWebhookEvent{
				EventType:  model.WebhookEventQueryAccessSubmitted,
				OccurredAt: now,
				Summary: map[string]any{
					"entityType":               model.IMCallbackEntityQueryAccessRequest,
					"entityId":                 uint64(88),
					"entityKey":                "QAR-000088",
					"kind":                     string(model.QueryAccessRequestKindDisclosureReveal),
					"targetName":               "crm-stg-pg",
					"databaseName":             "crm",
					"schemaName":               "app",
					"objectName":               "customers",
					"columnName":               "phone",
					"columnPath":               "app.customers.phone",
					"requestedDurationMinutes": 30,
					"reason":                   "Investigate bounce issue",
					"environmentTier":          model.EnvironmentTierStaging,
					"imApprovalEligible":       true,
					"consolePath":              "/query-access?requestId=88",
				},
			},
			wantConsoleLink: "https://console.controlhub.example/query-access?requestId=88",
			wantSnippets:    []string{"disclosure_reveal", "app.customers.phone", "30m", "query_access_request"},
		},
		{
			name: "staging export_exception query_access_request",
			ev: model.GovernanceWebhookEvent{
				EventType:  model.WebhookEventQueryAccessSubmitted,
				OccurredAt: now,
				Summary: map[string]any{
					"entityType":               model.IMCallbackEntityQueryAccessRequest,
					"entityId":                 uint64(89),
					"kind":                     string(model.QueryAccessRequestKindExportException),
					"targetName":               "crm-stg-pg",
					"databaseName":             "crm",
					"requestedDurationMinutes": 60,
					"environmentTier":          model.EnvironmentTierDevelopment,
					"imApprovalEligible":       true,
				},
			},
			wantConsoleLink: "https://console.controlhub.example/query-access?requestId=89",
			wantSnippets:    []string{"export_exception", "60m", "query_access_request"},
		},
	}

	for _, tc := range cases {
		for _, format := range formats {
			raw, err := FormatPayloadWithOptions(format, "dlv_v118_1", tc.ev, opts)
			if err != nil {
				t.Fatalf("%s format %s: %v", tc.name, format, err)
			}
			text := string(raw)
			if strings.Contains(text, "controlhub://im-action") {
				t.Fatalf("%s format %s leaked forbidden placeholder controlhub://im-action: %s", tc.name, format, text)
			}
			if !strings.Contains(text, "Approve") || !strings.Contains(text, "Reject") {
				t.Fatalf("%s format %s missing Approve/Reject buttons: %s", tc.name, format, text)
			}
			if !strings.Contains(text, tc.wantConsoleLink) {
				t.Fatalf("%s format %s missing console link %q: %s", tc.name, format, tc.wantConsoleLink, text)
			}
			for _, snip := range tc.wantSnippets {
				// DingTalk renders summary key/values as markdown lines rather than formatted Slack/Feishu/WeCom highlights.
				if format == model.WebhookPayloadFormatDingTalk && (snip == "data_export_ticket" || snip == "query_access_request" || snip == "30m" || snip == "60m") {
					continue
				}
				if !strings.Contains(text, snip) {
					t.Fatalf("%s format %s missing %q in payload: %s", tc.name, format, snip, text)
				}
			}
			if format == model.WebhookPayloadFormatDingTalk {
				if !strings.Contains(text, tc.wantConsoleLink+"#approve") || !strings.Contains(text, tc.wantConsoleLink+"#reject") {
					t.Fatalf("%s dingtalk missing live actionURL fragments: %s", tc.name, text)
				}
			}
		}

		// Even when ConsoleOrigin is unset, DingTalk MUST NEVER emit controlhub://im-action/...
		rawNoOrigin, err := FormatPayload(model.WebhookPayloadFormatDingTalk, "dlv_v118_no_origin", tc.ev)
		if err != nil {
			t.Fatalf("%s dingtalk without ConsoleOrigin: %v", tc.name, err)
		}
		if strings.Contains(string(rawNoOrigin), "controlhub://") {
			t.Fatalf("%s dingtalk without ConsoleOrigin emitted controlhub:// URI: %s", tc.name, string(rawNoOrigin))
		}
	}
}

func TestFormatDBHealthDigestPayload_AllChannels(t *testing.T) {
	now := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	ev := model.GovernanceWebhookEvent{
		EventType:  model.WebhookEventDBHealthDigest,
		OccurredAt: now,
		Summary: map[string]any{
			"generatedAt":        now.Format(time.RFC3339),
			"lookbackHours":      24,
			"openIncidentsCount": 2,
			"consolePath":        "/db-diagnostics",
			"fleetHealth": map[string]any{
				"totalTargets":     10,
				"healthyCount":     7,
				"warningCount":     2,
				"criticalCount":    1,
				"unreachableCount": 0,
			},
			"topDegradedTargets": []any{
				map[string]any{
					"resourceId":          77,
					"displayName":         "orders-prod-replica",
					"engine":              "mysql",
					"environmentName":     "production",
					"status":              "critical",
					"replicationLagMs":    4200,
					"maxLockWaitMs":       1500,
					"pgXidFreezeRatioPct": 55.2,
					"deadlockDelta":       2,
				},
			},
			"topSlowQueries": []any{
				map[string]any{
					"resourceId":     77,
					"displayName":    "orders-prod-replica",
					"schemaName":     "orders",
					"digest":         "a1b2c3d4e5f60718",
					"totalLatencyMs": 196000.0,
					"avgLatencyMs":   612.5,
					"countStar":      320,
				},
			},
			"pendingApprovals": map[string]any{
				"pendingChanges":             3,
				"pendingDataExports":         1,
				"pendingQueryAccessRequests": 2,
				"pendingDisclosureReveals":   1,
				"totalPending":               6,
			},
			"markdownPreview": "### ControlHub Daily Database Health Digest\n- **Fleet Health:** 7 healthy / 2 warning / 1 critical / 0 unreachable (total 10)\n- `orders-prod-replica` (mysql, critical) lag=4200ms",
		},
	}

	opts := FormatOptions{ConsoleOrigin: "https://console.controlhub.example"}
	formats := []string{
		model.WebhookPayloadFormatControlHub,
		model.WebhookPayloadFormatSlack,
		model.WebhookPayloadFormatFeishu,
		model.WebhookPayloadFormatDingTalk,
		model.WebhookPayloadFormatWeCom,
	}
	for _, format := range formats {
		raw, err := FormatPayloadWithOptions(format, "dlv_digest_1", ev, opts)
		if err != nil {
			t.Fatalf("FormatPayloadWithOptions(%s): %v", format, err)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("format %s invalid JSON: %v", format, err)
		}
		text := string(raw)
		if !strings.Contains(text, "orders-prod-replica") {
			t.Fatalf("format %s missing top degraded target: %s", format, text)
		}
		if format != model.WebhookPayloadFormatControlHub {
			if !strings.Contains(text, "7") || !strings.Contains(text, "https://console.controlhub.example/db-diagnostics") {
				t.Fatalf("format %s missing fleet counts or console link: %s", format, text)
			}
		}
	}
}

func TestFormatDBHealthDigestPayload_SlackSeparatesUnreachableFromCritical(t *testing.T) {
	now := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	ev := model.GovernanceWebhookEvent{
		EventType:  model.WebhookEventDBHealthDigest,
		OccurredAt: now,
		Summary: map[string]any{
			"generatedAt":        now.Format(time.RFC3339),
			"lookbackHours":      24,
			"openIncidentsCount": 1,
			"consolePath":        "/db-diagnostics",
			"fleetHealth": map[string]any{
				"totalTargets":     5,
				"healthyCount":     3,
				"warningCount":     1,
				"criticalCount":    0,
				"unreachableCount": 1,
			},
		},
	}
	raw, err := FormatPayloadWithOptions(model.WebhookPayloadFormatSlack, "dlv_slack_unreach", ev, FormatOptions{
		ConsoleOrigin: "https://console.controlhub.example",
	})
	if err != nil {
		t.Fatalf("FormatPayloadWithOptions(slack): %v", err)
	}
	text := string(raw)
	if !strings.Contains(text, "critical=0, unreachable=1") {
		t.Fatalf("slack fallback text must separate critical=0 from unreachable=1: %s", text)
	}
	if !strings.Contains(text, "Critical `0` | Unreachable `1`") {
		t.Fatalf("slack fleet health field must display Critical `0` | Unreachable `1`: %s", text)
	}
}

func TestConsoleOriginValidation_RejectsMalformedAndFallsBackToRelative(t *testing.T) {
	badOrigins := []string{
		"https://console.example?lang=en",
		"https://console.example#frag",
		"https://user:pass@console.example",
		"https://console.example/subpath",
		"javascript:alert(1)",
		"https://",
		"ftp://console.example",
		"",
	}
	for _, raw := range badOrigins {
		if got := normalizeConsoleOrigin(raw); got != "" {
			t.Errorf("normalizeConsoleOrigin(%q) = %q, want empty", raw, got)
		}
		if link := buildConsoleLink(raw, "/query/exports?ticketId=55"); link != "/query/exports?ticketId=55" {
			t.Errorf("buildConsoleLink(%q, path) = %q, want relative fallback", raw, link)
		}
		if actionURL := buildDingTalkActionURL(raw, "/query/exports?ticketId=55", "approve"); actionURL != "/query/exports?ticketId=55#approve" {
			t.Errorf("buildDingTalkActionURL(%q) = %q, want relative action URL", raw, actionURL)
		}
	}

	if got := normalizeConsoleOrigin("https://CONSOLE.example:443/"); got != "https://console.example" {
		t.Fatalf("normalizeConsoleOrigin canonical = %q", got)
	}
	if got := normalizeConsoleOrigin("https://console.example:8443/"); got != "https://console.example:8443" {
		t.Fatalf("normalizeConsoleOrigin custom port = %q", got)
	}
	if got := buildConsoleLink("https://console.example", "//evil.example/phish"); got != "https://console.example" {
		t.Fatalf("buildConsoleLink scheme-relative path = %q, want origin only", got)
	}

	// End-to-end card rendering with query-bearing ConsoleOrigin falls back cleanly without injecting path into ?lang=en.
	ev := model.GovernanceWebhookEvent{
		EventType:  model.WebhookEventDataExportSubmitted,
		OccurredAt: time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC),
		Summary: map[string]any{
			"entityType":         model.IMCallbackEntityDataExportTicket,
			"entityId":           uint64(55),
			"entityKey":          "EXP-000055",
			"environmentTier":    model.EnvironmentTierStaging,
			"imApprovalEligible": true,
			"consolePath":        "/query/exports?ticketId=55",
		},
	}
	raw, err := FormatPayloadWithOptions(model.WebhookPayloadFormatDingTalk, "dlv_bad_origin", ev, FormatOptions{
		ConsoleOrigin: "https://console.example?lang=en",
	})
	if err != nil {
		t.Fatalf("FormatPayloadWithOptions(dingtalk): %v", err)
	}
	text := string(raw)
	if strings.Contains(text, "?lang=en/query/exports") || strings.Contains(text, "lang=en") {
		t.Fatalf("malformed ConsoleOrigin polluted actionURL: %s", text)
	}
	if !strings.Contains(text, "/query/exports?ticketId=55#approve") {
		t.Fatalf("expected clean relative fallback actionURL: %s", text)
	}
}

func TestBuildSyntheticTestWebhookEvent_NonActionablePreviews(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	for _, evType := range model.SupportedGovernanceWebhookTestEventTypes() {
		ev := buildSyntheticTestWebhookEvent(evType, 7, 1, now)
		if ev.EventType != evType {
			t.Fatalf("eventType = %q, want %q", ev.EventType, evType)
		}
		for _, format := range model.SupportedGovernanceWebhookPayloadFormats() {
			raw, err := FormatPayloadWithOptions(format, "dlv_test_"+evType, ev, FormatOptions{
				ConsoleOrigin: "https://console.controlhub.example",
			})
			if err != nil {
				t.Fatalf("FormatPayloadWithOptions(%s, %s): %v", format, evType, err)
			}
			text := string(raw)
			// Synthetic test cards MUST NEVER render actionable IM approval buttons.
			if strings.Contains(text, `"action_id":"controlhub_approve"`) ||
				strings.Contains(text, `"button_list"`) ||
				strings.Contains(text, `"tag":"action"`) && evType == model.WebhookEventDataExportSubmitted {
				t.Fatalf("synthetic %s preview in %s rendered actionable buttons: %s", evType, format, text)
			}
		}
	}
}

func TestFormatInteractiveCards_EmbedsEntityVersion(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	ev := model.GovernanceWebhookEvent{
		EventType:  model.WebhookEventChangeSubmitted,
		OccurredAt: now,
		Summary: map[string]any{
			"entityType":         model.IMCallbackEntityChangeRequest,
			"entityId":           uint64(42),
			"entityKey":          "CHG-000042",
			"entityVersion":      uint64(5),
			"title":              "Version-pinned staging change",
			"status":             model.ChangeStatusPendingApproval,
			"riskLevel":          model.ChangeRiskLow,
			"environmentTier":    model.EnvironmentTierStaging,
			"imApprovalEligible": true,
			"consolePath":        "/changes/42",
		},
	}

	slackRaw, err := FormatPayload(model.WebhookPayloadFormatSlack, "dlv_ver_slack", ev)
	if err != nil {
		t.Fatalf("FormatPayload(slack): %v", err)
	}
	if !strings.Contains(string(slackRaw), `\"entityVersion\":5`) {
		t.Fatalf("slack card missing entityVersion=5: %s", string(slackRaw))
	}

	feishuRaw, err := FormatPayload(model.WebhookPayloadFormatFeishu, "dlv_ver_feishu", ev)
	if err != nil {
		t.Fatalf("FormatPayload(feishu): %v", err)
	}
	if !strings.Contains(string(feishuRaw), `"entityVersion":5`) {
		t.Fatalf("feishu card missing entityVersion=5: %s", string(feishuRaw))
	}

	wecomRaw, err := FormatPayload(model.WebhookPayloadFormatWeCom, "dlv_ver_wecom", ev)
	if err != nil {
		t.Fatalf("FormatPayload(wecom): %v", err)
	}
	if !strings.Contains(string(wecomRaw), `"ch:change_request:42:5:approve"`) || !strings.Contains(string(wecomRaw), `"ch:change_request:42:5:reject"`) {
		t.Fatalf("wecom card missing versioned action keys: %s", string(wecomRaw))
	}
}
