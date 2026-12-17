package outbox

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/webhook"
)

func TestIncidentOutboxPayloadFormatting_NoLeakAcrossAllFiveFormats(t *testing.T) {
	resID := uint64(42)
	payloadJSON, err := MarshalSanitizedIncidentPayload(IncidentPayloadInput{
		EventType:           model.WebhookEventIncidentTriggered,
		OccurredAt:          time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC),
		IncidentID:          7,
		IncidentKey:         "INC-000007",
		Title:               "HighCPU on `orders-api` *prod* [runbook](https://evil.test)",
		Priority:            "p1",
		State:               "triggered",
		StateVersion:        1,
		TeamSlug:            "payments",
		EnvironmentSlug:     "production",
		ResourceID:          &resID,
		ResourceDisplayName: "Orders API",
	})
	if err != nil {
		t.Fatalf("MarshalSanitizedIncidentPayload: %v", err)
	}

	var ev model.GovernanceWebhookEvent
	if err := json.Unmarshal([]byte(payloadJSON), &ev); err != nil {
		t.Fatalf("unmarshal sanitized payload: %v", err)
	}
	for _, forbidden := range []string{"annotations", "generatorUrl", "runbookUrl", "email", "@"} {
		if strings.Contains(strings.ToLower(payloadJSON), strings.ToLower(forbidden)) {
			t.Fatalf("sanitized payload leaked forbidden substring %q: %s", forbidden, payloadJSON)
		}
	}

	for _, format := range model.SupportedGovernanceWebhookPayloadFormats() {
		raw, err := webhook.FormatPayload(format, "dlv_test_incident_1", ev)
		if err != nil {
			t.Fatalf("FormatPayload(%s): %v", format, err)
		}
		if len(raw) == 0 || len(raw) > 8192 {
			t.Fatalf("FormatPayload(%s) unexpected len=%d", format, len(raw))
		}
		var parsed map[string]any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("FormatPayload(%s) produced invalid JSON: %v (%s)", format, err, string(raw))
		}
		s := string(raw)
		if !strings.Contains(s, "INC-000007") {
			t.Fatalf("FormatPayload(%s) missing incidentKey: %s", format, s)
		}
		for _, forbidden := range []string{"annotations", "generatorUrl", "@example.com"} {
			if strings.Contains(s, forbidden) {
				t.Fatalf("FormatPayload(%s) leaked %q: %s", format, forbidden, s)
			}
		}
	}
}

func TestDataExportOutboxPayloadFormatting_ZeroRawSQLOrJustificationLeak(t *testing.T) {
	// Synthetic SQL and sensitive customer values pasted into free-text justification
	// MUST NEVER appear in durable ops_event_outbox JSON or any outbound IM card.
	syntheticSQL := "SELECT id, ssn_secret, phone FROM vip_customers WHERE card_no = '4111-2222-3333-4444'"
	customerMarker := "CUST_MARKER_99887766"
	rawReason := "Urgent audit for " + customerMarker + " running: " + syntheticSQL + " contact alice.vip@bank.example"

	payloadJSON, err := MarshalSanitizedDataExportPayload(DataExportPayloadInput{
		OccurredAt:         time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC),
		TicketID:           109,
		TargetResourceID:   55,
		TargetName:         "crm-staging-mysql",
		Engine:             "mysql",
		DatabaseName:       "crm",
		Format:             "csv",
		MaxRows:            500,
		MaskingMode:        "masked",
		Reason:             rawReason,
		Status:             model.DataExportStatusPendingApproval,
		RequesterUserID:    17,
		RequesterName:      "alice@bank.example",
		EnvironmentTier:    model.EnvironmentTierStaging,
		IMApprovalEligible: true,
	})
	if err != nil {
		t.Fatalf("MarshalSanitizedDataExportPayload: %v", err)
	}

	forbiddenTokens := []string{
		"SELECT",
		"ssn_secret",
		"vip_customers",
		"4111-2222-3333-4444",
		customerMarker,
		"alice.vip@bank.example",
		"alice@bank.example",
	}
	for _, tok := range forbiddenTokens {
		if strings.Contains(payloadJSON, tok) {
			t.Fatalf("persisted data_export.submitted outbox JSON leaked %q: %s", tok, payloadJSON)
		}
	}
	if !strings.Contains(payloadJSON, `"hasJustification":true`) || !strings.Contains(payloadJSON, dataExportControlledReasonIndicator) {
		t.Fatalf("persisted outbox JSON missing controlled justification indicator: %s", payloadJSON)
	}

	var ev model.GovernanceWebhookEvent
	if err := json.Unmarshal([]byte(payloadJSON), &ev); err != nil {
		t.Fatalf("unmarshal data export payload: %v", err)
	}
	for _, format := range model.SupportedGovernanceWebhookPayloadFormats() {
		raw, err := webhook.FormatPayloadWithOptions(format, "dlv_export_zero_leak", ev, webhook.FormatOptions{
			ConsoleOrigin: "https://console.controlhub.example",
		})
		if err != nil {
			t.Fatalf("FormatPayloadWithOptions(%s): %v", format, err)
		}
		rendered := string(raw)
		for _, tok := range forbiddenTokens {
			if strings.Contains(rendered, tok) {
				t.Fatalf("formatted %s card leaked %q: %s", format, tok, rendered)
			}
		}
		if !strings.Contains(rendered, dataExportControlledReasonIndicator) {
			t.Fatalf("formatted %s card missing controlled justification guidance: %s", format, rendered)
		}
	}
}
