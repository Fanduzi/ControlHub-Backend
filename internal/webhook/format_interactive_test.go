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
			name: "staging export_exception query access request (P2-1)",
			ev: model.GovernanceWebhookEvent{
				EventType:  model.WebhookEventQueryAccessSubmitted,
				OccurredAt: now,
				Summary: map[string]any{
					"entityType":         model.IMCallbackEntityQueryAccessRequest,
					"entityId":           uint64(103),
					"kind":               string(model.QueryAccessRequestKindExportException),
					"environmentTier":    model.EnvironmentTierStaging,
					"imApprovalEligible": true,
					"consolePath":        "/query-access-requests",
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
