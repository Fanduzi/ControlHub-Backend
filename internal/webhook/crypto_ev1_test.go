package webhook

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/credvault"
)

func TestSecretCipher_SupportsWH1_CV1_And_EV1_RoundTripAndRollback(t *testing.T) {
	const jwtSecret = "webhook-ev1-test-jwt-secret-0123456789abcdef"
	const rawURL = "https://hooks.slack.com/services/T12345/B67890/SuperSecretTokenXYZ"
	const signingSecret = "whsec_super_secret_12345"

	// 1. Create legacy wh1 ciphertexts.
	wh1Cipher, err := NewSecretCipher(jwtSecret)
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}
	wh1URLCT, err := wh1Cipher.EncryptURL(7, rawURL)
	if err != nil {
		t.Fatalf("EncryptURL(wh1): %v", err)
	}
	wh1SigCT, err := wh1Cipher.EncryptSigningSecret(7, signingSecret)
	if err != nil {
		t.Fatalf("EncryptSigningSecret(wh1): %v", err)
	}

	// 2. Spin up mock HTTP KMS and attach to keyring.
	store := map[string][]byte{}
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/wrap":
			var req struct {
				PlaintextDEK string `json:"plaintextDek"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			dek, _ := base64.StdEncoding.DecodeString(req.PlaintextDEK)
			tok := make([]byte, 8)
			_, _ = io.ReadFull(rand.Reader, tok)
			wrapped := base64.StdEncoding.EncodeToString(tok)
			mu.Lock()
			store[wrapped] = dek
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]string{"wrappedDek": wrapped})
		case "/v1/unwrap":
			var req struct {
				WrappedDEK string `json:"wrappedDek"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			dek := store[req.WrappedDEK]
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]string{"plaintextDek": base64.StdEncoding.EncodeToString(dek)})
		}
	}))
	defer srv.Close()

	prov, err := credvault.NewHTTPKMSProvider(credvault.HTTPKMSConfig{
		Endpoint:     srv.URL,
		RemoteKeyID:  "webhook-kms-key",
		LogicalKeyID: "kms_http_webhook",
		HTTPConfig:   credvault.KMSHTTPConfig{AllowInsecureHTTP: true, AllowLoopback: true},
	})
	if err != nil {
		t.Fatalf("NewHTTPKMSProvider: %v", err)
	}
	baseKR, err := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x22}, credvault.KeySizeBytes), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	kmsKR, err := baseKR.WithExternalProvider(prov, 30*time.Second)
	if err != nil {
		t.Fatalf("WithExternalProvider: %v", err)
	}
	defer kmsKR.Close()

	kmsCipher, err := NewKeyringSecretCipher(kmsKR, jwtSecret)
	if err != nil {
		t.Fatalf("NewKeyringSecretCipher: %v", err)
	}

	// Rewrap wh1 -> ev1.
	newURL, evURLCT, evSigCT, changed, err := kmsCipher.RewrapRowContext(context.Background(), 7, rawURL, wh1URLCT, wh1SigCT)
	if err != nil || !changed {
		t.Fatalf("RewrapRowContext(wh1->ev1) = (changed=%v err=%v)", changed, err)
	}
	if !strings.HasPrefix(evURLCT, "ev1.kms_http_webhook.") || !strings.HasPrefix(evSigCT, "ev1.kms_http_webhook.") {
		t.Fatalf("expected ev1 ciphertexts, got url=%q sig=%q", evURLCT, evSigCT)
	}
	if strings.Contains(newURL, "SuperSecretTokenXYZ") {
		t.Fatalf("redacted URL still contained secret: %q", newURL)
	}

	// Idempotent rewrap check on ev1 -> unchanged.
	_, _, _, changed2, err := kmsCipher.RewrapRowContext(context.Background(), 7, newURL, evURLCT, evSigCT)
	if err != nil || changed2 {
		t.Fatalf("idempotent ev1 rewrap = (changed=%v err=%v)", changed2, err)
	}

	// Decrypt ev1 URL and signing secret.
	gotURL, err := kmsCipher.DecryptURL(7, evURLCT)
	if err != nil || gotURL != rawURL {
		t.Fatalf("DecryptURL(ev1) = (%q, %v)", gotURL, err)
	}
	gotSig, err := kmsCipher.DecryptSigningSecret(7, evSigCT)
	if err != nil || gotSig != signingSecret {
		t.Fatalf("DecryptSigningSecret(ev1) = (%q, %v)", gotSig, err)
	}

	// Rollback ev1 -> cv1.
	rollbackKR, err := baseKR.WithLegacyExternalProvider(prov, 30*time.Second)
	if err != nil {
		t.Fatalf("WithLegacyExternalProvider: %v", err)
	}
	defer rollbackKR.Close()
	rbCipher, err := NewKeyringSecretCipher(rollbackKR, jwtSecret)
	if err != nil {
		t.Fatalf("NewKeyringSecretCipher(rollback): %v", err)
	}
	_, cvURLCT, cvSigCT, changed3, err := rbCipher.RewrapRowContext(context.Background(), 7, newURL, evURLCT, evSigCT)
	if err != nil || !changed3 {
		t.Fatalf("rollback RewrapRowContext(ev1->cv1) = (changed=%v err=%v)", changed3, err)
	}
	if !strings.HasPrefix(cvURLCT, "cv1.k1.") || !strings.HasPrefix(cvSigCT, "cv1.k1.") {
		t.Fatalf("expected cv1.k1 ciphertexts, got url=%q sig=%q", cvURLCT, cvSigCT)
	}
	plainOnlyCipher, _ := NewKeyringSecretCipher(baseKR, "")
	if u, err := plainOnlyCipher.DecryptURL(7, cvURLCT); err != nil || u != rawURL {
		t.Fatalf("DecryptURL after rollback = (%q, %v)", u, err)
	}
	if s, err := plainOnlyCipher.DecryptSigningSecret(7, cvSigCT); err != nil || s != signingSecret {
		t.Fatalf("DecryptSigningSecret after rollback = (%q, %v)", s, err)
	}
}
