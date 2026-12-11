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
