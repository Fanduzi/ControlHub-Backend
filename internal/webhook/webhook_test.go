package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func TestSecretCipher_RoundTripAndTamperRejection(t *testing.T) {
	c, err := NewSecretCipher("super-secret-master-key")
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}
	ct, err := c.Encrypt("whsec_my-signing-secret-123456")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if ct == "whsec_my-signing-secret-123456" {
		t.Fatal("ciphertext must not match plaintext")
	}
	plain, err := c.Decrypt(ct)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if plain != "whsec_my-signing-secret-123456" {
		t.Fatalf("Decrypt = %q, want original secret", plain)
	}

	other, _ := NewSecretCipher("different-master-key")
	if _, err := other.Decrypt(ct); err == nil {
		t.Fatal("expected decryption failure with wrong master secret")
	}
	if _, err := c.Decrypt("wh1.corrupted"); err == nil {
		t.Fatal("expected decryption failure for corrupted ciphertext")
	}
}

func TestValidateURL_SSRFProtection(t *testing.T) {
	validPublic := []string{
		"https://hooks.example.com/controlhub",
		"https://203.0.114.10:8443/events",
	}
	for _, u := range validPublic {
		if _, err := ValidateURL(u, false); err != nil {
			t.Fatalf("expected valid public url %q, got err=%v", u, err)
		}
	}

	forbidden := []string{
		"http://hooks.example.com/insecure",
		"https://localhost/hook",
		"https://127.0.0.1/hook",
		"https://10.0.0.5/hook",
		"https://169.254.169.254/latest/meta-data",
		"https://100.64.0.1/cgnat",
		"https://[::1]/hook",
		"https://[::ffff:127.0.0.1]/hook",
		"https://metadata.internal/hook",
		"ftp://hooks.example.com/hook",
	}
	for _, u := range forbidden {
		if _, err := ValidateURL(u, false); !errors.Is(err, ErrURLForbidden) {
			t.Fatalf("expected ErrURLForbidden for %q, got err=%v", u, err)
		}
	}

	// Nonproduction explicit override allows loopback http for local testing/E2E.
	if _, err := ValidateURL("http://127.0.0.1:9999/webhook", true); err != nil {
		t.Fatalf("allowPrivate=true rejected loopback http: %v", err)
	}

	// Embedded userinfo & fragments always rejected.
	if _, err := ValidateURL("https://user:pass@hooks.example.com/hook", true); !errors.Is(err, ErrURLInvalid) {
		t.Fatalf("expected ErrURLInvalid for embedded userinfo, got %v", err)
	}
	if _, err := ValidateURL("https://hooks.example.com/hook#frag", true); !errors.Is(err, ErrURLInvalid) {
		t.Fatalf("expected ErrURLInvalid for fragment, got %v", err)
	}

	// Direct IP checks including IPv4-mapped IPv6.
	for _, raw := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.1.1", "::1", "::ffff:169.254.169.254", "fc00::1"} {
		if !IsDisallowedAddr(netip.MustParseAddr(raw)) {
			t.Fatalf("expected %s to be disallowed", raw)
		}
	}
	if IsDisallowedAddr(netip.MustParseAddr("93.184.216.34")) {
		t.Fatal("expected public IP 93.184.216.34 to be allowed")
	}
}

func TestSafeHTTPClient_BlocksRedirectsAndDialTimeLoopback(t *testing.T) {
	redirectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com/target", http.StatusFound)
	}))
	defer redirectServer.Close()

	// Production safe client rejects dialing loopback at dial time even if URL check is bypassed.
	strictClient := NewSafeHTTPClient(2*time.Second, false)
	req, _ := http.NewRequest(http.MethodPost, redirectServer.URL, nil)
	if _, err := strictClient.Do(req); !errors.Is(err, ErrURLForbidden) {
		t.Fatalf("strict dialer must block loopback at dial time, got err=%v", err)
	}

	// Nonproduction client allows dialing local test server, but STILL never follows redirects.
	nonProdClient := NewSafeHTTPClient(2*time.Second, true)
	req2, _ := http.NewRequest(http.MethodPost, redirectServer.URL, nil)
	resp, err := nonProdClient.Do(req2)
	if err != nil {
		t.Fatalf("nonProdClient.Do: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected raw 302 (no redirect follow), got %d", resp.StatusCode)
	}
}

type memoryTargetStore struct {
	mu         sync.Mutex
	records    []model.GovernanceWebhookRecord
	updates    []string
	deliveries []model.GovernanceWebhookDelivery
	nextID     uint64
}

func (s *memoryTargetStore) ListActiveByEventType(_ context.Context, eventType string) ([]model.GovernanceWebhookRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.GovernanceWebhookRecord
	for _, r := range s.records {
		if !r.IsActive {
			continue
		}
		for _, et := range r.EventTypes {
			if et == eventType {
				out = append(out, r)
				break
			}
		}
	}
	return out, nil
}

func (s *memoryTargetStore) UpdateDeliveryStatus(_ context.Context, _ uint64, _ time.Time, status string, _ *int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updates = append(s.updates, status)
	return nil
}

func (s *memoryTargetStore) RecordDelivery(_ context.Context, rec DeliveryRecordInput) (model.GovernanceWebhookDelivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	d := model.GovernanceWebhookDelivery{
		ID:             s.nextID,
		WebhookID:      rec.WebhookID,
		DeliveryUUID:   rec.DeliveryUUID,
		EventType:      rec.EventType,
		PayloadFormat:  rec.PayloadFormat,
		Status:         rec.Status,
		HTTPStatus:     rec.HTTPStatus,
		Attempts:       rec.Attempts,
		ErrorSummary:   rec.ErrorSummary,
		PayloadJSON:    rec.PayloadJSON,
		ReplayedFromID: rec.ReplayedFromID,
		CreatedAt:      rec.CreatedAt,
		CompletedAt:    rec.CompletedAt,
	}
	s.deliveries = append(s.deliveries, d)
	return d, nil
}

func TestDispatcher_AsyncDeliveryHMACAndRetries(t *testing.T) {
	cipher, err := NewSecretCipher("dispatch-test-master-secret")
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}
	const signingSecret = "whsec_verify_hmac_1234567890"
	ct, err := cipher.Encrypt(signingSecret)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	var attempts atomic.Int32
	var receivedSig, receivedEvent, receivedTS, receivedBody string
	done := make(chan struct{}, 1)

	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		body, _ := io.ReadAll(r.Body)
		if n == 1 {
			// Fail first attempt with 503 to verify retry backoff.
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		receivedSig = r.Header.Get("X-ControlHub-Signature-256")
		receivedEvent = r.Header.Get("X-ControlHub-Event")
		receivedTS = r.Header.Get("X-ControlHub-Timestamp")
		receivedBody = string(body)
		w.WriteHeader(http.StatusOK)
		select {
		case done <- struct{}{}:
		default:
		}
	}))
	defer receiver.Close()

	store := &memoryTargetStore{
		records: []model.GovernanceWebhookRecord{
			{
				GovernanceWebhook: model.GovernanceWebhook{
					ID:         1,
					Name:       "ops-hook",
					URL:        receiver.URL,
					EventTypes: []string{model.WebhookEventQueryAccessApproved},
					IsActive:   true,
				},
				SigningSecretCiphertext: ct,
			},
		},
	}

	d := NewDispatcher(store, cipher, DispatcherOptions{
		QueueCapacity: 8,
		WorkerCount:   2,
		AllowPrivate:  true,
		Backoffs:      []time.Duration{20 * time.Millisecond, 40 * time.Millisecond},
	})
	defer d.Close()

	actorID := uint64(42)
	d.Emit(model.GovernanceWebhookEvent{
		EventType:   model.WebhookEventQueryAccessApproved,
		ActorUserID: &actorID,
		Summary:     map[string]any{"requestId": 7},
	})

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for retried webhook delivery")
	}
	d.Close()

	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
	if receivedEvent != model.WebhookEventQueryAccessApproved {
		t.Fatalf("event header = %q", receivedEvent)
	}
	wantSig := SignPayload(signingSecret, receivedTS, []byte(receivedBody))
	if receivedSig != wantSig {
		t.Fatalf("signature = %q, want %q", receivedSig, wantSig)
	}
	if d.DeliveredCount() != 1 || d.FailedCount() != 0 {
		t.Fatalf("counts delivered=%d failed=%d, want 1/0", d.DeliveredCount(), d.FailedCount())
	}
	if len(store.deliveries) != 1 || store.deliveries[0].Attempts != 2 || store.deliveries[0].Status != "succeeded" || store.deliveries[0].PayloadFormat != model.WebhookPayloadFormatControlHub {
		t.Fatalf("unexpected persisted deliveries: %+v", store.deliveries)
	}
}

func TestFormatPayload_AllSupportedFormatsAndReplayHMAC(t *testing.T) {
	actorID := uint64(7)
	targetID := uint64(22)
	ev := model.GovernanceWebhookEvent{
		EventType:        model.WebhookEventQueryAccessApproved,
		OccurredAt:       time.Date(2026, 12, 9, 21, 0, 0, 0, time.UTC),
		ActorUserID:      &actorID,
		TargetResourceID: &targetID,
		Summary: map[string]any{
			"requestId": 19,
			"duration":  60,
		},
	}

	// 1. ControlHub default format.
	chBytes, err := FormatPayload(model.WebhookPayloadFormatControlHub, "whd_1", ev)
	if err != nil {
		t.Fatalf("format controlhub: %v", err)
	}
	var chObj map[string]any
	if err := json.Unmarshal(chBytes, &chObj); err != nil {
		t.Fatalf("unmarshal controlhub: %v", err)
	}
	if chObj["deliveryId"] != "whd_1" || chObj["eventType"] != model.WebhookEventQueryAccessApproved {
		t.Fatalf("unexpected controlhub payload: %s", string(chBytes))
	}

	// 2. Slack Block Kit format.
	slackBytes, err := FormatPayload(model.WebhookPayloadFormatSlack, "whd_2", ev)
	if err != nil {
		t.Fatalf("format slack: %v", err)
	}
	var slackObj struct {
		Text   string           `json:"text"`
		Blocks []map[string]any `json:"blocks"`
	}
	if err := json.Unmarshal(slackBytes, &slackObj); err != nil {
		t.Fatalf("unmarshal slack: %v", err)
	}
	if !strings.Contains(slackObj.Text, model.WebhookEventQueryAccessApproved) || len(slackObj.Blocks) < 3 {
		t.Fatalf("unexpected slack payload: %s", string(slackBytes))
	}

	// 3. Feishu interactive card format.
	feishuBytes, err := FormatPayload(model.WebhookPayloadFormatFeishu, "whd_3", ev)
	if err != nil {
		t.Fatalf("format feishu: %v", err)
	}
	var feishuObj struct {
		MsgType string         `json:"msg_type"`
		Card    map[string]any `json:"card"`
	}
	if err := json.Unmarshal(feishuBytes, &feishuObj); err != nil {
		t.Fatalf("unmarshal feishu: %v", err)
	}
	if feishuObj.MsgType != "interactive" || feishuObj.Card["header"] == nil || feishuObj.Card["elements"] == nil {
		t.Fatalf("unexpected feishu payload: %s", string(feishuBytes))
	}

	// 4. DingTalk markdown format.
	dtBytes, err := FormatPayload(model.WebhookPayloadFormatDingTalk, "whd_4", ev)
	if err != nil {
		t.Fatalf("format dingtalk: %v", err)
	}
	var dtObj struct {
		MsgType  string `json:"msgtype"`
		Markdown struct {
			Title string `json:"title"`
			Text  string `json:"text"`
		} `json:"markdown"`
	}
	if err := json.Unmarshal(dtBytes, &dtObj); err != nil {
		t.Fatalf("unmarshal dingtalk: %v", err)
	}
	if dtObj.MsgType != "markdown" || !strings.Contains(dtObj.Markdown.Title, model.WebhookEventQueryAccessApproved) || !strings.Contains(dtObj.Markdown.Text, "whd_4") {
		t.Fatalf("unexpected dingtalk payload: %s", string(dtBytes))
	}

	// 5. Unsupported format rejected.
	if _, err := FormatPayload("unknown", "whd_5", ev); err == nil {
		t.Fatal("expected error for unsupported format")
	}

	// 6. SendReplay transmits stored payload with fresh delivery ID & verified HMAC.
	const signingSecret = "whsec_replay_verify_1234567890"
	var gotSig, gotTS, gotDelivery, gotDeliveryAlias, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotSig = r.Header.Get("X-ControlHub-Signature-256")
		gotTS = r.Header.Get("X-ControlHub-Timestamp")
		gotDelivery = r.Header.Get("X-ControlHub-Delivery-Id")
		gotDeliveryAlias = r.Header.Get("X-ControlHub-Delivery")
		gotBody = string(b)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := NewDispatcher(&memoryTargetStore{}, nil, DispatcherOptions{AllowPrivate: true})
	defer d.Close()
	out := d.SendReplay(context.Background(), srv.URL, signingSecret, model.WebhookPayloadFormatSlack, model.WebhookEventQueryAccessApproved, slackBytes)
	if out.Status != "succeeded" || out.HTTPStatus == nil || *out.HTTPStatus != http.StatusOK || out.DeliveryUUID == "" {
		t.Fatalf("unexpected replay outcome: %+v", out)
	}
	if gotDelivery != out.DeliveryUUID || gotDeliveryAlias != out.DeliveryUUID {
		t.Fatalf("delivery headers mismatch: id=%q alias=%q want=%q", gotDelivery, gotDeliveryAlias, out.DeliveryUUID)
	}
	if wantSig := SignPayload(signingSecret, gotTS, []byte(gotBody)); gotSig != wantSig {
		t.Fatalf("replay signature = %q, want %q", gotSig, wantSig)
	}
}
