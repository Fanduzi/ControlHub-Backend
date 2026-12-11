package webhook

import (
	"bytes"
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

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
)

func TestSecretCipher_RoundTripAndTamperRejection(t *testing.T) {
	c, err := NewSecretCipher("super-secret-master-key")
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}
	ct, err := c.EncryptSigningSecret(1, "whsec_my-signing-secret-123456")
	if err != nil {
		t.Fatalf("EncryptSigningSecret: %v", err)
	}
	if ct == "whsec_my-signing-secret-123456" {
		t.Fatal("ciphertext must not match plaintext")
	}
	plain, err := c.DecryptSigningSecret(1, ct)
	if err != nil {
		t.Fatalf("DecryptSigningSecret: %v", err)
	}
	if plain != "whsec_my-signing-secret-123456" {
		t.Fatalf("DecryptSigningSecret = %q, want original secret", plain)
	}

	other, _ := NewSecretCipher("different-master-key")
	if _, err := other.DecryptSigningSecret(1, ct); err == nil {
		t.Fatal("expected decryption failure with wrong master secret")
	}
	if _, err := c.DecryptSigningSecret(1, "wh1.corrupted"); err == nil {
		t.Fatal("expected decryption failure for corrupted ciphertext")
	}
}

func TestSecretCipher_KeyringMigrationAADBindingAndDerivedFallback(t *testing.T) {
	const legacyMaster = "legacy-jwt-master-secret-0123456789"
	legacyWH1, err := NewSecretCipher(legacyMaster)
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}
	wh1CT, err := legacyWH1.EncryptSigningSecret(42, "whsec_original_signing_secret")
	if err != nil || !strings.HasPrefix(wh1CT, "wh1.") {
		t.Fatalf("wh1 encrypt = (%q, %v)", wh1CT, err)
	}

	key1 := bytes.Repeat([]byte{0x11}, credvault.KeySizeBytes)
	key2 := bytes.Repeat([]byte{0x22}, credvault.KeySizeBytes)
	kr1, err := credvault.NewKeyring("k1", key1, nil)
	if err != nil {
		t.Fatalf("NewKeyring k1: %v", err)
	}

	// P0-1 & P1-1: Encountering wh1. without JWT_SECRET returns ErrLegacyWebhookSecretRequired.
	noLegacyCipher, err := NewKeyringSecretCipher(kr1, "")
	if err != nil {
		t.Fatalf("NewKeyringSecretCipher no legacy: %v", err)
	}
	if _, err := noLegacyCipher.DecryptSigningSecret(42, wh1CT); !errors.Is(err, ErrLegacyWebhookSecretRequired) {
		t.Fatalf("wh1 decrypt without legacy secret err = %v, want ErrLegacyWebhookSecretRequired", err)
	}
	if _, _, _, _, err := noLegacyCipher.RewrapRow(42, "https://hooks.example.com/ok", "", wh1CT); !errors.Is(err, ErrLegacyWebhookSecretRequired) {
		t.Fatalf("wh1 RewrapRow without legacy secret err = %v, want ErrLegacyWebhookSecretRequired", err)
	}

	// P0-1: Derived-to-explicit keyring migration (JWT_SECRET-only -> CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY).
	derivedKR, err := credvault.NewDerivedKeyring(legacyMaster, nil)
	if err != nil {
		t.Fatalf("NewDerivedKeyring: %v", err)
	}
	derivedOnlyCipher := legacyWH1.WithKeyring(derivedKR)
	rawSlack := "https://hooks.slack.com/services/T12345678/B87654321/derivedFallback9999"
	derivedURLCT, err := derivedOnlyCipher.EncryptURL(77, rawSlack)
	if err != nil || !strings.HasPrefix(derivedURLCT, "cv1.derived-v1.") {
		t.Fatalf("derived EncryptURL = (%q, %v)", derivedURLCT, err)
	}
	derivedSigCT, err := derivedOnlyCipher.EncryptSigningSecret(77, "whsec_derived_secret_7777")
	if err != nil || !strings.HasPrefix(derivedSigCT, "cv1.derived-v1.") {
		t.Fatalf("derived EncryptSigningSecret = (%q, %v)", derivedSigCT, err)
	}

	// Both serverboot (WithKeyring) and CLI (NewKeyringSecretCipher with legacyMaster) MUST decrypt
	// AND rewrap cv1.derived-v1. onto explicit primary k1 without manual legacy key injection!
	for name, upgraded := range map[string]*SecretCipher{
		"WithKeyring":            legacyWH1.WithKeyring(kr1),
		"NewKeyringSecretCipher": func() *SecretCipher { c, _ := NewKeyringSecretCipher(kr1, legacyMaster); return c }(),
	} {
		if plain, err := upgraded.DecryptURL(77, derivedURLCT); err != nil || plain != rawSlack {
			t.Fatalf("%s failed to decrypt derived-v1 URL: (%q, %v)", name, plain, err)
		}
		if plain, err := upgraded.DecryptSigningSecret(77, derivedSigCT); err != nil || plain != "whsec_derived_secret_7777" {
			t.Fatalf("%s failed to decrypt derived-v1 secret: (%q, %v)", name, plain, err)
		}
		rwURL, rwURLCT, rwSigCT, rwChanged, rwErr := upgraded.RewrapRow(77, RedactURL(rawSlack), derivedURLCT, derivedSigCT)
		if rwErr != nil || !rwChanged || rwURL != "https://hooks.slack.com/services/****/****/****9999" {
			t.Fatalf("%s RewrapRow derived-v1 = (url=%q changed=%v err=%v)", name, rwURL, rwChanged, rwErr)
		}
		if !strings.HasPrefix(rwURLCT, "cv1.k1.") || !strings.HasPrefix(rwSigCT, "cv1.k1.") {
			t.Fatalf("%s expected cv1.k1 envelopes after rewrap, got urlCT=%q sigCT=%q", name, rwURLCT, rwSigCT)
		}
		if plain, err := noLegacyCipher.DecryptURL(77, rwURLCT); err != nil || plain != rawSlack {
			t.Fatalf("%s primary-only k1 failed to decrypt rewrapped URL: (%q, %v)", name, plain, err)
		}
		if plain, err := noLegacyCipher.DecryptSigningSecret(77, rwSigCT); err != nil || plain != "whsec_derived_secret_7777" {
			t.Fatalf("%s primary-only k1 failed to decrypt rewrapped secret: (%q, %v)", name, plain, err)
		}
	}

	c1 := legacyWH1.WithKeyring(kr1)

	// RewrapRow upgrades legacy wh1 signing secret AND backfills legacy NULL url_ciphertext!
	rawFeishu := "https://open.feishu.cn/open-apis/bot/v2/hook/secret-token-1234abcd"
	newURL, newURLCT, newSigCT, changed, err := c1.RewrapRow(42, rawFeishu, "", wh1CT)
	if err != nil || !changed {
		t.Fatalf("RewrapRow k1 = (changed=%v, err=%v)", changed, err)
	}
	if newURL != "https://open.feishu.cn/open-apis/bot/v2/hook/****abcd" {
		t.Fatalf("newURL = %q", newURL)
	}
	if !strings.HasPrefix(newURLCT, "cv1.k1.") || !strings.HasPrefix(newSigCT, "cv1.k1.") {
		t.Fatalf("expected cv1.k1 envelopes, got urlCT=%q sigCT=%q", newURLCT, newSigCT)
	}
	if plain, err := c1.DecryptURL(42, newURLCT); err != nil || plain != rawFeishu {
		t.Fatalf("DecryptURL k1 = (%q, %v)", plain, err)
	}
	if plain, err := c1.DecryptSigningSecret(42, newSigCT); err != nil || plain != "whsec_original_signing_secret" {
		t.Fatalf("DecryptSigningSecret k1 = (%q, %v)", plain, err)
	}

	// P0-2: Per-row and per-column AAD binding rejects cross-row AND cross-column ciphertext swaps!
	if _, err := c1.DecryptURL(43, newURLCT); err == nil {
		t.Fatal("P0-2 violation: cross-row url_ciphertext swap (42 -> 43) decrypted!")
	}
	if _, err := c1.DecryptSigningSecret(43, newSigCT); err == nil {
		t.Fatal("P0-2 violation: cross-row signing_secret_ciphertext swap (42 -> 43) decrypted!")
	}
	if _, err := c1.DecryptSigningSecret(42, newURLCT); err == nil {
		t.Fatal("P0-2 violation: cross-column swap (url_ciphertext -> signing_secret_ciphertext on row 42) decrypted!")
	}
	if _, err := c1.DecryptURL(42, newSigCT); err == nil {
		t.Fatal("P0-2 violation: cross-column swap (signing_secret_ciphertext -> url_ciphertext on row 42) decrypted!")
	}

	// Second pass under k1 is an idempotent no-op.
	_, _, _, changed2, err := c1.RewrapRow(42, newURL, newURLCT, newSigCT)
	if err != nil || changed2 {
		t.Fatalf("second RewrapRow k1 = (changed=%v, err=%v), want no-op", changed2, err)
	}

	// Rotate k1 -> k2: RewrapRow upgrades cv1.k1 -> cv1.k2 and decrypts with primary-only k2!
	kr2, err := credvault.NewKeyring("k2", key2, map[string][]byte{"k1": key1})
	if err != nil {
		t.Fatalf("NewKeyring k2: %v", err)
	}
	c2, err := NewKeyringSecretCipher(kr2, "")
	if err != nil {
		t.Fatalf("NewKeyringSecretCipher: %v", err)
	}
	newURL2, newURLCT2, newSigCT2, changed3, err := c2.RewrapRow(42, newURL, newURLCT, newSigCT)
	if err != nil || !changed3 || newURL2 != newURL {
		t.Fatalf("RewrapRow k2 = (url=%q changed=%v err=%v)", newURL2, changed3, err)
	}
	if !strings.HasPrefix(newURLCT2, "cv1.k2.") || !strings.HasPrefix(newSigCT2, "cv1.k2.") {
		t.Fatalf("expected cv1.k2 envelopes, got urlCT=%q sigCT=%q", newURLCT2, newSigCT2)
	}
	kr2Only, _ := credvault.NewKeyring("k2", key2, nil)
	c2Only, _ := NewKeyringSecretCipher(kr2Only, "")
	if plain, err := c2Only.DecryptURL(42, newURLCT2); err != nil || plain != rawFeishu {
		t.Fatalf("primary-only k2 DecryptURL = (%q, %v)", plain, err)
	}
	if plain, err := c2Only.DecryptSigningSecret(42, newSigCT2); err != nil || plain != "whsec_original_signing_secret" {
		t.Fatalf("primary-only k2 DecryptSigningSecret = (%q, %v)", plain, err)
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
	ct, err := cipher.EncryptSigningSecret(1, signingSecret)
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
