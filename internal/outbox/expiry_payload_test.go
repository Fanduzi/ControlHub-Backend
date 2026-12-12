package outbox

import (
	"encoding/json"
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
