package webhook

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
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
	mu      sync.Mutex
	records []model.GovernanceWebhookRecord
	updates []string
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
}
