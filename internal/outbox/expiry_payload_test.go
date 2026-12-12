package outbox

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func TestMarshalSanitizedExpiryPayload_DecodesCleanlyAndNeverDeadLetters(t *testing.T) {
	now := time.Date(2026, 6, 22, 12, 0, 0, 0, time.UTC)
	resID := uint64(42)

	for _, evType := range []string{model.WebhookEventExpiryWarning, model.WebhookEventExpiryCritical} {
		raw, err := MarshalSanitizedExpiryPayload(ExpiryPayloadInput{
			EventType:        evType,
			OccurredAt:       now,
			TargetResourceID: &resID,
			ItemKind:         model.ExpiryItemKindTLSCert,
			ItemID:           42,
			DisplayName:      "payments-gateway-prod",
			Bucket:           model.ExpiryBucket7d,
			ExpiresAt:        now.Add(5 * 24 * time.Hour),
			DaysRemaining:    5,
			EnvironmentSlug:  "production",
		})
		if err != nil {
			t.Fatalf("MarshalSanitizedExpiryPayload(%s): %v", evType, err)
		}
		ev, err := decodeOutboxWebhookEvent(Event{
			EventType:   evType,
			PayloadJSON: raw,
			CreatedAt:   now,
		})
		if err != nil {
			t.Fatalf("decodeOutboxWebhookEvent(%s) failed (would dead-letter!): %v", evType, err)
		}
		if ev.EventType != evType {
			t.Fatalf("EventType = %q, want %q", ev.EventType, evType)
		}
		if ev.Summary["consolePath"] != "/expiry-radar" || ev.Summary["itemKind"] != model.ExpiryItemKindTLSCert {
			t.Fatalf("unexpected summary: %#v", ev.Summary)
		}
		var rawMap map[string]any
		if err := json.Unmarshal([]byte(raw), &rawMap); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
	}
}

func TestMarshalSanitizedExpiryPayload_NeverLeaksEmailsInDisplayName(t *testing.T) {
	now := time.Date(2026, 6, 22, 12, 0, 0, 0, time.UTC)

	// Personal principal named with an email address must serialize as safe ID-based label.
	credRaw, err := MarshalSanitizedExpiryPayload(ExpiryPayloadInput{
		EventType:     model.WebhookEventExpiryCritical,
		OccurredAt:    now,
		ItemKind:      model.ExpiryItemKindMachineCredential,
		ItemID:        77,
		DisplayName:   "ops@example.invalid",
		Bucket:        model.ExpiryBucket1d,
		ExpiresAt:     now.Add(12 * time.Hour),
		DaysRemaining: 0,
	})
	if err != nil {
		t.Fatalf("MarshalSanitizedExpiryPayload credential: %v", err)
	}
	if strings.Contains(credRaw, "ops@example.invalid") || strings.Contains(credRaw, "@") {
		t.Fatalf("credential payload leaked email: %s", credRaw)
	}
	if !strings.Contains(credRaw, `"credential#77"`) {
		t.Fatalf("expected credential#77 label in payload, got: %s", credRaw)
	}

	// Non-credential display names containing embedded emails must also be scrubbed.
	resID := uint64(99)
	tlsRaw, err := MarshalSanitizedExpiryPayload(ExpiryPayloadInput{
		EventType:        model.WebhookEventExpiryWarning,
		OccurredAt:       now,
		TargetResourceID: &resID,
		ItemKind:         model.ExpiryItemKindTLSCert,
		ItemID:           99,
		DisplayName:      "payments-gw (contact ops@example.invalid)",
		Bucket:           model.ExpiryBucket14d,
		ExpiresAt:        now.Add(10 * 24 * time.Hour),
		DaysRemaining:    10,
		EnvironmentSlug:  "production",
	})
	if err != nil {
		t.Fatalf("MarshalSanitizedExpiryPayload tls: %v", err)
	}
	if strings.Contains(tlsRaw, "ops@example.invalid") {
		t.Fatalf("tls payload leaked embedded email: %s", tlsRaw)
	}
	if !strings.Contains(tlsRaw, "payments-gw") {
		t.Fatalf("expected non-email portion of tls displayName preserved, got: %s", tlsRaw)
	}
}
