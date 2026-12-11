package webhook

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func TestDispatcherDeliverOnce_WeComRateLimitIsRetryableAndSingleAttempt(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if got := r.Header.Get("X-ControlHub-Delivery-Id"); got != "dlv_deterministic_1" {
			t.Errorf("X-ControlHub-Delivery-Id = %q, want dlv_deterministic_1", got)
		}
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"errcode":45009,"errmsg":"api freq out of limit"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	cipher, err := NewSecretCipher("deliver-once-test-secret")
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}
	urlCipher, err := cipher.EncryptURL(11, srv.URL)
	if err != nil {
		t.Fatalf("encrypt url: %v", err)
	}
	secretCipher, err := cipher.EncryptSigningSecret(11, "whsec_deliver_once_secret_123456")
	if err != nil {
		t.Fatalf("encrypt secret: %v", err)
	}

	store := &recordingWebhookStore{}
	disp := NewDispatcher(store, cipher, DispatcherOptions{
		AllowPrivate: true,
		AttemptTime:  2 * time.Second,
	})
	defer disp.Close()

	target := model.GovernanceWebhookRecord{
		GovernanceWebhook: model.GovernanceWebhook{
			ID:            11,
			Name:          "WeCom Ops",
			URL:           srv.URL,
			PayloadFormat: model.WebhookPayloadFormatWeCom,
			EventTypes:    []string{model.WebhookEventIncidentTriggered},
			IsActive:      true,
		},
		URLCiphertext:           urlCipher,
		SigningSecretCiphertext: secretCipher,
	}
	ev := model.GovernanceWebhookEvent{
		EventType:  model.WebhookEventIncidentTriggered,
		OccurredAt: time.Now().UTC(),
		Summary:    map[string]any{"incidentKey": "INC-000011", "priority": "p1", "state": "triggered"},
	}
	outboxID := uint64(501)

	// Attempt 1: WeCom 45009 must execute exactly 1 HTTP call and report Retryable=true.
	outcome1 := disp.DeliverOnce(context.Background(), target, ev, "dlv_deterministic_1", &outboxID)
	if outcome1.Succeeded || !outcome1.Retryable {
		t.Fatalf("attempt 1 outcome = %+v, want Succeeded=false Retryable=true", outcome1)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits after attempt 1 = %d, want exactly 1 (no hidden internal retries)", hits.Load())
	}

	// Attempt 2: succeeds with same deterministic delivery ID and persists OutboxEventID.
	outcome2 := disp.DeliverOnce(context.Background(), target, ev, "dlv_deterministic_1", &outboxID)
	if !outcome2.Succeeded {
		t.Fatalf("attempt 2 outcome = %+v, want Succeeded=true", outcome2)
	}
	if hits.Load() != 2 {
		t.Fatalf("hits after attempt 2 = %d, want 2", hits.Load())
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.deliveries) != 2 {
		t.Fatalf("persisted deliveries = %d, want 2", len(store.deliveries))
	}
	if store.deliveries[1].OutboxEventID == nil || *store.deliveries[1].OutboxEventID != outboxID {
		t.Fatalf("delivery.OutboxEventID = %v, want %d", store.deliveries[1].OutboxEventID, outboxID)
	}
}
