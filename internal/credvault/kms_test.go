package credvault

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type stubEnvelopeProvider struct {
	name          string
	keyID         string
	kek           []byte
	generateCalls atomic.Int32
	decryptCalls  atomic.Int32
	healthCalls   atomic.Int32
	failDecrypt   bool
}

func newStubEnvelopeProvider(name, keyID string) *stubEnvelopeProvider {
	kek := make([]byte, KeySizeBytes)
	for i := range kek {
		kek[i] = byte(i*7 + 13)
	}
	return &stubEnvelopeProvider{name: name, keyID: keyID, kek: kek}
}

func (s *stubEnvelopeProvider) Name() string  { return s.name }
func (s *stubEnvelopeProvider) KeyID() string { return s.keyID }

func (s *stubEnvelopeProvider) GenerateDataKey(_ context.Context, aad string) ([]byte, []byte, error) {
	s.generateCalls.Add(1)
	dek := make([]byte, KeySizeBytes)
	if _, err := io.ReadFull(rand.Reader, dek); err != nil {
		return nil, nil, err
	}
	aead, err := newGCM(s.kek)
	if err != nil {
		return nil, nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	_, _ = io.ReadFull(rand.Reader, nonce)
	wrapped := aead.Seal(nonce, nonce, dek, []byte(aad))
	return dek, wrapped, nil
}

func (s *stubEnvelopeProvider) DecryptDataKey(_ context.Context, wrappedDEK []byte, aad string) ([]byte, error) {
	s.decryptCalls.Add(1)
	if s.failDecrypt {
		return nil, ErrKMSUnavailable
	}
	aead, err := newGCM(s.kek)
	if err != nil {
		return nil, err
	}
	ns := aead.NonceSize()
	if len(wrappedDEK) <= ns {
		return nil, ErrDecryptFailed
	}
	return aead.Open(nil, wrappedDEK[:ns], wrappedDEK[ns:], []byte(aad))
}

func (s *stubEnvelopeProvider) CheckHealth(_ context.Context) (KMSHealthStatus, error) {
	s.healthCalls.Add(1)
	return KMSHealthStatus{Provider: s.name, KeyID: s.keyID, Healthy: true, KeyState: "Enabled"}, nil
}

func TestEnvelopeEV1_RoundTrip_AAD_Tamper_And_LegacyCV1_Rollback(t *testing.T) {
	localKey := bytes.Repeat([]byte{0x42}, KeySizeBytes)
	baseKR, err := NewKeyring("local-v1", localKey, nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	// Seed a legacy cv1 ciphertext before switching to external KMS.
	legacyCT, legacyKID, err := baseKR.Encrypt("ORDER_MYSQL_RO", "legacy-dsn-secret")
	if err != nil {
		t.Fatalf("legacy encrypt: %v", err)
	}
	if legacyKID != "local-v1" || !strings.HasPrefix(legacyCT, "cv1.local-v1.") {
		t.Fatalf("unexpected legacy cv1: kid=%q ct=%q", legacyKID, legacyCT)
	}

	prov := newStubEnvelopeProvider(ProviderNameVaultTransit, "kms_vault_prod_main")
	kmsKR, err := baseKR.WithExternalProvider(prov, 60*time.Second)
	if err != nil {
		t.Fatalf("WithExternalProvider: %v", err)
	}
	defer kmsKR.Close()

	if kmsKR.PrimaryKeyID() != "kms_vault_prod_main" || kmsKR.ProviderName() != ProviderNameVaultTransit || !kmsKR.IsExternalKMS() {
		t.Fatalf("unexpected kms keyring metadata: provider=%s keyId=%s", kmsKR.ProviderName(), kmsKR.PrimaryKeyID())
	}

	// Legacy cv1 ciphertext remains transparently decryptable and marked NeedsRewrap.
	if !kmsKR.NeedsRewrap(legacyCT) {
		t.Fatal("legacy cv1 envelope must need rewrap when external KMS is active")
	}
	plainLegacy, err := kmsKR.Decrypt("ORDER_MYSQL_RO", legacyCT)
	if err != nil || plainLegacy != "legacy-dsn-secret" {
		t.Fatalf("decrypt legacy cv1 via KMS keyring = (%q, %v)", plainLegacy, err)
	}

	// Rewrap upgrades cv1 -> ev1.
	evCT, rewrapped, err := kmsKR.Rewrap("ORDER_MYSQL_RO", legacyCT)
	if err != nil || !rewrapped {
		t.Fatalf("rewrap cv1 -> ev1 = (%v, %v)", rewrapped, err)
	}
	if !strings.HasPrefix(evCT, "ev1.kms_vault_prod_main.") {
		t.Fatalf("expected ev1 envelope, got %q", evCT)
	}
	if kmsKR.NeedsRewrap(evCT) {
		t.Fatal("fresh ev1 envelope must not need rewrap")
	}
	ver, kid, err := ParseEnvelopeHeader(evCT)
	if err != nil || ver != ExternalEnvelopeVersion || kid != "kms_vault_prod_main" {
		t.Fatalf("ParseEnvelopeHeader = (%q, %q, %v)", ver, kid, err)
	}

	// Decrypt ev1 twice: second call hits unwrap cache.
	got1, err := kmsKR.Decrypt("ORDER_MYSQL_RO", evCT)
	if err != nil || got1 != "legacy-dsn-secret" {
		t.Fatalf("decrypt ev1 #1 = (%q, %v)", got1, err)
	}
	got2, err := kmsKR.Decrypt("ORDER_MYSQL_RO", evCT)
	if err != nil || got2 != "legacy-dsn-secret" {
		t.Fatalf("decrypt ev1 #2 = (%q, %v)", got2, err)
	}
	if prov.decryptCalls.Load() != 1 {
		t.Fatalf("expected unwrap cache hit (1 decrypt call), got %d", prov.decryptCalls.Load())
	}

	// Cross-ref AAD transplant MUST fail.
	if _, err := kmsKR.Decrypt("OTHER_REF", evCT); err == nil {
		t.Fatal("expected AAD mismatch failure for wrong credentialRef")
	}
	// Tampered ciphertext MUST fail.
	tampered := evCT[:len(evCT)-2] + "AA"
	if tampered == evCT {
		tampered = evCT[:len(evCT)-2] + "BB"
	}
	if _, err := kmsKR.Decrypt("ORDER_MYSQL_RO", tampered); err == nil {
		t.Fatal("expected tamper failure")
	}

	// SelfTest exercises live round-trip without mutating state.
	st, err := kmsKR.SelfTest(context.Background())
	if err != nil || !st.Healthy {
		t.Fatalf("SelfTest = (%+v, %v)", st, err)
	}

	// Rollback mode: env active + legacy external KMS provider decrypts ev1 and rewraps back to cv1.
	rollbackKR, err := baseKR.WithLegacyExternalProvider(prov, 30*time.Second)
	if err != nil {
		t.Fatalf("WithLegacyExternalProvider: %v", err)
	}
	defer rollbackKR.Close()
	if rollbackKR.ProviderName() != ProviderNameEnv || rollbackKR.LegacyProviderName() != ProviderNameVaultTransit {
		t.Fatalf("unexpected rollback metadata: provider=%s legacy=%s", rollbackKR.ProviderName(), rollbackKR.LegacyProviderName())
	}
	if !rollbackKR.NeedsRewrap(evCT) {
		t.Fatal("ev1 envelope must need rewrap during rollback to env")
	}
	backCT, changed, err := rollbackKR.Rewrap("ORDER_MYSQL_RO", evCT)
	if err != nil || !changed || !strings.HasPrefix(backCT, "cv1.local-v1.") {
		t.Fatalf("rollback rewrap = (changed=%v ct=%q err=%v)", changed, backCT, err)
	}
	backPlain, err := baseKR.Decrypt("ORDER_MYSQL_RO", backCT)
	if err != nil || backPlain != "legacy-dsn-secret" {
		t.Fatalf("decrypt rolled-back cv1 = (%q, %v)", backPlain, err)
	}
}

func TestDeriveLogicalKeyID_AllProvidersSafeForVARCHAR64(t *testing.T) {
	cases := []struct {
		provider string
		raw      string
	}{
		{ProviderNameAWSKMS, "arn:aws:kms:us-east-1:123456789012:key/1234abcd-12ab-34cd-56ef-1234567890ab"},
		{ProviderNameAWSKMS, "arn:aws:kms:us-west-2:123456789012:key/1234abcd-12ab-34cd-56ef-1234567890ab"},
		{ProviderNameAWSKMS, "alias/controlhub/production/master-key"},
		{ProviderNameVaultTransit, "prod/transit/controlhub-master-key"},
		{ProviderNameHTTPKMS, "corp.kms/tenant-a:master#v1"},
	}
	seen := make(map[string]struct{})
	for _, tc := range cases {
		id := DeriveLogicalKeyID(tc.provider, tc.raw)
		if err := ValidateKeyID(id); err != nil {
			t.Fatalf("DeriveLogicalKeyID(%q, %q) = %q failed ValidateKeyID: %v", tc.provider, tc.raw, id, err)
		}
		if len(id) > 64 {
			t.Fatalf("DeriveLogicalKeyID exceeded VARCHAR(64): %d (%q)", len(id), id)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("DeriveLogicalKeyID collision on %q", id)
		}
		seen[id] = struct{}{}
	}
}

func TestAWSSigV4_DeterministicVector(t *testing.T) {
	payload := []byte(`{"KeyId":"alias/controlhub","KeySpec":"AES_256"}`)
	req, err := http.NewRequest(http.MethodPost, "https://kms.us-east-1.amazonaws.com/", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "TrentService.GenerateDataKey")

	ts := time.Date(2026, 12, 11, 18, 0, 0, 0, time.UTC)
	SignAWSKMSRequest(req, payload, "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "SESSIONTOK123", "us-east-1", ts)

	if got := req.Header.Get("X-Amz-Date"); got != "20261211T180000Z" {
		t.Fatalf("X-Amz-Date = %q", got)
	}
	payloadHashSum := sha256.Sum256(payload)
	payloadHash := hex.EncodeToString(payloadHashSum[:])
	if got := req.Header.Get("X-Amz-Content-Sha256"); got != payloadHash {
		t.Fatalf("X-Amz-Content-Sha256 = %q, want %q", got, payloadHash)
	}

	// Independently compute expected AWS SigV4 canonical signature.
	wantSignedHeaders := "content-type;host;x-amz-content-sha256;x-amz-date;x-amz-security-token;x-amz-target"
	canonHeaders := strings.Join([]string{
		"content-type:application/x-amz-json-1.1",
		"host:kms.us-east-1.amazonaws.com",
		"x-amz-content-sha256:" + payloadHash,
		"x-amz-date:20261211T180000Z",
		"x-amz-security-token:SESSIONTOK123",
		"x-amz-target:TrentService.GenerateDataKey",
	}, "\n") + "\n"
	canonReq := strings.Join([]string{"POST", "/", "", canonHeaders, wantSignedHeaders, payloadHash}, "\n")
	crHash := sha256.Sum256([]byte(canonReq))
	scope := "20261211/us-east-1/kms/aws4_request"
	sts := strings.Join([]string{"AWS4-HMAC-SHA256", "20261211T180000Z", scope, hex.EncodeToString(crHash[:])}, "\n")

	hmacFn := func(k []byte, d string) []byte {
		m := hmac.New(sha256.New, k)
		m.Write([]byte(d))
		return m.Sum(nil)
	}
	kDate := hmacFn([]byte("AWS4wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"), "20261211")
	kReg := hmacFn(kDate, "us-east-1")
	kSvc := hmacFn(kReg, "kms")
	kSign := hmacFn(kSvc, "aws4_request")
	wantSig := hex.EncodeToString(hmacFn(kSign, sts))
	wantAuth := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/" + scope + ", SignedHeaders=" + wantSignedHeaders + ", Signature=" + wantSig

	if got := req.Header.Get("Authorization"); got != wantAuth {
		t.Fatalf("Authorization mismatch:\ngot:  %s\nwant: %s", got, wantAuth)
	}
}

func TestVaultTransitProvider_WireContract_NoContextUnlessDerived(t *testing.T) {
	const sentinelToken = "hvs.SENTINEL_VAULT_TOKEN_DO_NOT_LEAK"
	const sentinelPlaintext = "SUPER_SECRET_MYSQL_PASSWORD_999"

	dekStore := map[string][]byte{}
	var mu sync.Mutex
	var sawContextOnNonDerived atomic.Bool
	var sawPlaintextSecret atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Vault-Token") != sentinelToken {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errors":["permission denied: ` + sentinelToken + `"]}`))
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), sentinelPlaintext) {
			sawPlaintextSecret.Store(true)
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/transit/keys/app-key":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"latest_version": 3, "derived": false},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/transit/datakey/plaintext/app-key":
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			if _, hasCtx := req["context"]; hasCtx {
				sawContextOnNonDerived.Store(true)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			dek := make([]byte, KeySizeBytes)
			_, _ = io.ReadFull(rand.Reader, dek)
			ct := "vault:v3:" + base64.StdEncoding.EncodeToString(dek[:8])
			mu.Lock()
			dekStore[ct] = append([]byte(nil), dek...)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]string{
					"plaintext":  base64.StdEncoding.EncodeToString(dek),
					"ciphertext": ct,
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/transit/decrypt/app-key":
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			if _, hasCtx := req["context"]; hasCtx {
				sawContextOnNonDerived.Store(true)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			ct, _ := req["ciphertext"].(string)
			mu.Lock()
			dek, ok := dekStore[ct]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]string{"plaintext": base64.StdEncoding.EncodeToString(dek)},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tokFile := filepath.Join(t.TempDir(), "vault-token")
	if err := os.WriteFile(tokFile, []byte(sentinelToken+"\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}

	prov, err := NewVaultTransitProvider(VaultTransitConfig{
		Addr:      srv.URL,
		TokenFile: tokFile,
		Mount:     "transit",
		KeyName:   "app-key",
		Derived:   false,
		HTTPConfig: KMSHTTPConfig{
			AllowInsecureHTTP: true,
			AllowLoopback:     true,
		},
	})
	if err != nil {
		t.Fatalf("NewVaultTransitProvider: %v", err)
	}
	defer prov.Close()

	baseKR, _ := NewKeyring("local-v1", bytes.Repeat([]byte{0x11}, KeySizeBytes), nil)
	kr, err := baseKR.WithExternalProvider(prov, 30*time.Second)
	if err != nil {
		t.Fatalf("WithExternalProvider: %v", err)
	}
	defer kr.Close()

	health, err := kr.CheckHealth(context.Background())
	if err != nil || !health.Healthy || health.KeyVersion != "v3" {
		t.Fatalf("Vault CheckHealth = (%+v, %v)", health, err)
	}

	ct, kid, err := kr.Encrypt("DB_PROD_RO", sentinelPlaintext)
	if err != nil || kid != prov.KeyID() {
		t.Fatalf("Vault Encrypt = (%q, %v)", kid, err)
	}
	plain, err := kr.Decrypt("DB_PROD_RO", ct)
	if err != nil || plain != sentinelPlaintext {
		t.Fatalf("Vault Decrypt = (%q, %v)", plain, err)
	}
	if sawContextOnNonDerived.Load() {
		t.Fatal("Vault Transit must NOT send context when CONTROLHUB_KMS_VAULT_DERIVED is off")
	}
	if sawPlaintextSecret.Load() {
		t.Fatal("plaintext secret must NEVER cross the Vault Transit wire")
	}

	// Verify bad token error NEVER leaks token value.
	if err := os.WriteFile(tokFile, []byte("wrong-token"), 0o600); err != nil {
		t.Fatalf("overwrite token file: %v", err)
	}
	_, err = prov.CheckHealth(context.Background())
	if err == nil {
		t.Fatal("expected error with wrong Vault token")
	}
	if strings.Contains(err.Error(), sentinelToken) || strings.Contains(err.Error(), "wrong-token") {
		t.Fatalf("Vault error leaked token: %v", err)
	}
}

func TestAWSKMSAndHTTPKMSProviders_WireContracts(t *testing.T) {
	const sentinelPlaintext = "SUPER_SECRET_ALERT_HMAC_KEY"
	var sawPlaintext atomic.Bool
	dekStore := map[string]struct {
		dek []byte
		aad string
	}{}
	var mu sync.Mutex

	awsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), sentinelPlaintext) {
			sawPlaintext.Store(true)
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") ||
			!strings.Contains(r.Header.Get("Authorization"), "x-amz-target") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.Header.Get("X-Amz-Target") {
		case "TrentService.DescribeKey":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"KeyMetadata": map[string]any{"KeyState": "Enabled"},
			})
		case "TrentService.GenerateDataKey":
			var req struct {
				KeySpec           string            `json:"KeySpec"`
				EncryptionContext map[string]string `json:"EncryptionContext"`
			}
			_ = json.Unmarshal(body, &req)
			if req.KeySpec != "AES_256" || req.EncryptionContext["controlhub_app"] != "controlhub" || req.EncryptionContext["controlhub_aad"] == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			dek := make([]byte, KeySizeBytes)
			_, _ = io.ReadFull(rand.Reader, dek)
			blob := append([]byte("aws-wrapped:"), dek[:12]...)
			b64Blob := base64.StdEncoding.EncodeToString(blob)
			mu.Lock()
			dekStore[b64Blob] = struct {
				dek []byte
				aad string
			}{dek: append([]byte(nil), dek...), aad: req.EncryptionContext["controlhub_aad"]}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]string{
				"Plaintext":      base64.StdEncoding.EncodeToString(dek),
				"CiphertextBlob": b64Blob,
			})
		case "TrentService.Decrypt":
			var req struct {
				CiphertextBlob    string            `json:"CiphertextBlob"`
				EncryptionContext map[string]string `json:"EncryptionContext"`
			}
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			rec, ok := dekStore[req.CiphertextBlob]
			mu.Unlock()
			if !ok || rec.aad != req.EncryptionContext["controlhub_aad"] {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"Plaintext": base64.StdEncoding.EncodeToString(rec.dek),
			})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer awsSrv.Close()

	awsProv, err := NewAWSKMSProvider(AWSKMSConfig{
		Region:          "us-east-1",
		AWSKeyID:        "arn:aws:kms:us-east-1:123456789012:key/1234abcd-12ab-34cd-56ef-1234567890ab",
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "SECRETEXAMPLE",
		Endpoint:        awsSrv.URL,
		HTTPConfig:      KMSHTTPConfig{AllowInsecureHTTP: true, AllowLoopback: true},
	})
	if err != nil {
		t.Fatalf("NewAWSKMSProvider: %v", err)
	}
	baseKR, _ := NewKeyring("k1", bytes.Repeat([]byte{0x33}, KeySizeBytes), nil)
	awsKR, err := baseKR.WithExternalProvider(awsProv, 0) // cache disabled
	if err != nil {
		t.Fatalf("WithExternalProvider(aws): %v", err)
	}
	defer awsKR.Close()

	h, err := awsKR.CheckHealth(context.Background())
	if err != nil || !h.Healthy || h.KeyState != "Enabled" {
		t.Fatalf("AWS CheckHealth = (%+v, %v)", h, err)
	}
	ct, _, err := awsKR.Encrypt("alert-integration-secret:k123", sentinelPlaintext)
	if err != nil {
		t.Fatalf("AWS Encrypt: %v", err)
	}
	plain, err := awsKR.Decrypt("alert-integration-secret:k123", ct)
	if err != nil || plain != sentinelPlaintext {
		t.Fatalf("AWS Decrypt = (%q, %v)", plain, err)
	}

	// Generic HTTP KMS mock
	httpStore := map[string]struct {
		dek []byte
		aad string
	}{}
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer kms-bearer-xyz" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), sentinelPlaintext) {
			sawPlaintext.Store(true)
		}
		switch r.URL.Path {
		case "/v1/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/v1/wrap":
			var req struct {
				KeyID        string `json:"keyId"`
				PlaintextDEK string `json:"plaintextDek"`
				AAD          string `json:"aad"`
			}
			_ = json.Unmarshal(body, &req)
			dek, _ := base64.StdEncoding.DecodeString(req.PlaintextDEK)
			wrapped := base64.StdEncoding.EncodeToString([]byte("wrapped-" + req.KeyID + "-" + req.PlaintextDEK[:8]))
			mu.Lock()
			httpStore[wrapped] = struct {
				dek []byte
				aad string
			}{dek: dek, aad: req.AAD}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]string{"wrappedDek": wrapped})
		case "/v1/unwrap":
			var req struct {
				WrappedDEK string `json:"wrappedDek"`
				AAD        string `json:"aad"`
			}
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			rec, ok := httpStore[req.WrappedDEK]
			mu.Unlock()
			if !ok || rec.aad != req.AAD {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"plaintextDek": base64.StdEncoding.EncodeToString(rec.dek)})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer httpSrv.Close()

	httpProv, err := NewHTTPKMSProvider(HTTPKMSConfig{
		Endpoint:    httpSrv.URL,
		RemoteKeyID: "corp-master-key",
		BearerToken: "kms-bearer-xyz",
		HTTPConfig:  KMSHTTPConfig{AllowInsecureHTTP: true, AllowLoopback: true},
	})
	if err != nil {
		t.Fatalf("NewHTTPKMSProvider: %v", err)
	}
	httpKR, err := baseKR.WithExternalProvider(httpProv, 30*time.Second)
	if err != nil {
		t.Fatalf("WithExternalProvider(http): %v", err)
	}
	defer httpKR.Close()

	ct2, _, err := httpKR.Encrypt("mfa-totp:42", sentinelPlaintext)
	if err != nil {
		t.Fatalf("HTTP KMS Encrypt: %v", err)
	}
	plain2, err := httpKR.Decrypt("mfa-totp:42", ct2)
	if err != nil || plain2 != sentinelPlaintext {
		t.Fatalf("HTTP KMS Decrypt = (%q, %v)", plain2, err)
	}
	if sawPlaintext.Load() {
		t.Fatal("plaintext secret must NEVER cross AWS KMS or HTTP KMS wire")
	}
}

func TestKMSHTTP_SSRF_TLS_Redirect_SizeCap_Policy(t *testing.T) {
	deniedEvenWithLoopback := []string{
		"169.254.169.254",
		"fe80::1",
		"fd00:ec2::254",
		"100.100.100.200",
		"64:ff9b::169.254.169.254",
		"64:ff9b:1::10.0.0.1",
		"2002:a9fe:a9fe::1",
		"2001::1",
		"fd00:ec2::254%eth0",
		"0.0.0.0",
		"::",
		"255.255.255.255",
		"224.0.0.1",
	}
	for _, raw := range deniedEvenWithLoopback {
		addr := netip.MustParseAddr(raw)
		if !IsDeniedKMSAddr(addr, true) {
			t.Fatalf("expected %s to be unconditionally denied even with allowLoopback=true", raw)
		}
	}

	// RFC1918 & ULA allowed (Vault ClusterIP / AWS PrivateLink).
	for _, allowed := range []string{"10.0.1.5", "172.16.0.10", "192.168.1.20", "fd12:3456:789a::1", "54.239.28.85"} {
		addr := netip.MustParseAddr(allowed)
		if IsDeniedKMSAddr(addr, false) {
			t.Fatalf("expected %s to be allowed for KMS", allowed)
		}
	}

	// Loopback gated strictly on allowLoopback.
	for _, lb := range []string{"127.0.0.1", "::1"} {
		addr := netip.MustParseAddr(lb)
		if !IsDeniedKMSAddr(addr, false) {
			t.Fatalf("expected loopback %s denied when allowLoopback=false", lb)
		}
		if IsDeniedKMSAddr(addr, true) {
			t.Fatalf("expected loopback %s allowed when allowLoopback=true", lb)
		}
	}

	// URL validation checks.
	badURLs := []string{
		"http://vault.internal:8200",
		"https://user:pass@vault.internal:8200",
		"https://vault.internal:8200?foo=bar",
		"https://vault.internal:8200#frag",
		"https://metadata.google.internal",
		"https://metadata.goog",
		"https://metadata.tencentyun.com",
		"https://metadata.azure.internal",
		"https://instance-data.ec2.internal",
		"https://127.0.0.1:8200",
		"https://localhost:8200",
		"https://169.254.169.254",
	}
	for _, u := range badURLs {
		if _, err := ValidateKMSEndpointURL(u, false, false); err == nil {
			t.Fatalf("ValidateKMSEndpointURL(%q, false, false) expected error", u)
		}
	}

	// Redirect refusal and 64 KiB body cap.
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			http.Redirect(w, r, "/other", http.StatusFound)
		case "/v1/wrap":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("x"), MaxKMSResponseBytes+10))
		}
	}))
	defer redirectSrv.Close()

	prov, err := NewHTTPKMSProvider(HTTPKMSConfig{
		Endpoint:    redirectSrv.URL,
		RemoteKeyID: "k1",
		HTTPConfig:  KMSHTTPConfig{AllowInsecureHTTP: true, AllowLoopback: true},
	})
	if err != nil {
		t.Fatalf("NewHTTPKMSProvider: %v", err)
	}
	if _, err := prov.CheckHealth(context.Background()); err == nil {
		t.Fatal("expected 302 redirect to fail rather than follow")
	}
	if _, _, err := prov.GenerateDataKey(context.Background(), "aad"); !errors.Is(err, ErrKMSResponseInvalid) {
		t.Fatalf("oversized body err = %v, want ErrKMSResponseInvalid", err)
	}
}

func TestUnwrapCache_LRU_TTL_Singleflight_And_ZeroOnEvictClose(t *testing.T) {
	now := time.Date(2026, 12, 11, 18, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	cache := NewUnwrapCache(2, 30*time.Second, clock)
	if cache == nil {
		t.Fatal("expected non-nil unwrap cache")
	}

	// Singleflight deduplication on concurrent misses.
	var calls atomic.Int32
	gate := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dek, _, err := cache.GetOrUnwrap(context.Background(), "vault_transit", "k1", []byte("w1"), "aad1", func(_ context.Context) ([]byte, error) {
				calls.Add(1)
				<-gate
				return bytes.Repeat([]byte{0xaa}, KeySizeBytes), nil
			})
			if err != nil || len(dek) != KeySizeBytes || dek[0] != 0xaa {
				t.Errorf("unexpected dek result: len=%d err=%v", len(dek), err)
			}
			clear(dek)
		}()
	}
	time.Sleep(20 * time.Millisecond)
	close(gate)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("singleflight calls = %d, want 1", calls.Load())
	}

	// Cache hit after callers cleared their copies verifies stored slice is intact.
	got, hit, err := cache.GetOrUnwrap(context.Background(), "vault_transit", "k1", []byte("w1"), "aad1", func(_ context.Context) ([]byte, error) {
		t.Fatal("should not unwrap on cache hit")
		return nil, nil
	})
	if err != nil || !hit || got[0] != 0xaa {
		t.Fatalf("cache hit = (hit=%v b0=%x err=%v)", hit, got[0], err)
	}

	// Grab internal slice reference to assert clear(dek) on LRU eviction!
	cache.mu.Lock()
	evictedRef := cache.entries[buildUnwrapCacheKey("vault_transit", "k1", []byte("w1"), "aad1")].Value.(*unwrapCacheEntry).dek
	cache.mu.Unlock()

	// Insert 2 more entries to force LRU eviction of w1 (maxEntries=2).
	_, _, _ = cache.GetOrUnwrap(context.Background(), "vault_transit", "k1", []byte("w2"), "aad2", func(_ context.Context) ([]byte, error) {
		return bytes.Repeat([]byte{0xbb}, KeySizeBytes), nil
	})
	_, _, _ = cache.GetOrUnwrap(context.Background(), "vault_transit", "k1", []byte("w3"), "aad3", func(_ context.Context) ([]byte, error) {
		return bytes.Repeat([]byte{0xcc}, KeySizeBytes), nil
	})
	for i, b := range evictedRef {
		if b != 0 {
			t.Fatalf("evicted DEK byte[%d] = %x, expected zeroed slice", i, b)
		}
	}

	// TTL expiry re-unwraps.
	advance(31 * time.Second)
	var expiredCalls atomic.Int32
	_, hit, err = cache.GetOrUnwrap(context.Background(), "vault_transit", "k1", []byte("w3"), "aad3", func(_ context.Context) ([]byte, error) {
		expiredCalls.Add(1)
		return bytes.Repeat([]byte{0xdd}, KeySizeBytes), nil
	})
	if err != nil || hit || expiredCalls.Load() != 1 {
		t.Fatalf("expected TTL expiry miss: hit=%v calls=%d err=%v", hit, expiredCalls.Load(), err)
	}

	// Grab internal slice of w3 and verify Close zeroes it.
	cache.mu.Lock()
	closedRef := cache.entries[buildUnwrapCacheKey("vault_transit", "k1", []byte("w3"), "aad3")].Value.(*unwrapCacheEntry).dek
	cache.mu.Unlock()
	cache.Close()
	if cache.Len() != 0 {
		t.Fatalf("cache Len after Close = %d, want 0", cache.Len())
	}
	for i, b := range closedRef {
		if b != 0 {
			t.Fatalf("closed DEK byte[%d] = %x, expected zeroed slice", i, b)
		}
	}
}

func TestVaultTransitProvider_TokenFileBoundAndDerivedMismatch(t *testing.T) {
	// P1-1: oversized token file (> 8 KiB) must be rejected without unbounded allocation.
	oversizedFile := filepath.Join(t.TempDir(), "oversized-token")
	if err := os.WriteFile(oversizedFile, bytes.Repeat([]byte("a"), maxVaultTokenFileBytes+1), 0o600); err != nil {
		t.Fatalf("write oversized token file: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/transit/keys/derived-key":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"latest_version": 2, "derived": true},
			})
		case "/v1/transit/keys/plain-key":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"latest_version": 2, "derived": false},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	oversizedProv, err := NewVaultTransitProvider(VaultTransitConfig{
		Addr:       srv.URL,
		TokenFile:  oversizedFile,
		Mount:      "transit",
		KeyName:    "plain-key",
		HTTPConfig: KMSHTTPConfig{AllowInsecureHTTP: true, AllowLoopback: true},
	})
	if err != nil {
		t.Fatalf("NewVaultTransitProvider: %v", err)
	}
	defer oversizedProv.Close()
	if _, err := oversizedProv.CheckHealth(context.Background()); !errors.Is(err, ErrKMSConfigInvalid) {
		t.Fatalf("oversized token file CheckHealth err = %v, want ErrKMSConfigInvalid", err)
	}

	// P1-2: CheckHealth rejects both directions of derived mismatch.
	derivedOffProv, err := NewVaultTransitProvider(VaultTransitConfig{
		Addr:       srv.URL,
		Token:      "hvs.valid-token",
		Mount:      "transit",
		KeyName:    "derived-key",
		Derived:    false,
		HTTPConfig: KMSHTTPConfig{AllowInsecureHTTP: true, AllowLoopback: true},
	})
	if err != nil {
		t.Fatalf("NewVaultTransitProvider(derivedOff): %v", err)
	}
	defer derivedOffProv.Close()
	if st, err := derivedOffProv.CheckHealth(context.Background()); !errors.Is(err, ErrKMSConfigInvalid) || st.Healthy {
		t.Fatalf("derived=false against derived Vault key = (%+v, %v), want Healthy=false + ErrKMSConfigInvalid", st, err)
	}

	derivedOnProv, err := NewVaultTransitProvider(VaultTransitConfig{
		Addr:       srv.URL,
		Token:      "hvs.valid-token",
		Mount:      "transit",
		KeyName:    "plain-key",
		Derived:    true,
		HTTPConfig: KMSHTTPConfig{AllowInsecureHTTP: true, AllowLoopback: true},
	})
	if err != nil {
		t.Fatalf("NewVaultTransitProvider(derivedOn): %v", err)
	}
	defer derivedOnProv.Close()
	if st, err := derivedOnProv.CheckHealth(context.Background()); !errors.Is(err, ErrKMSConfigInvalid) || st.Healthy {
		t.Fatalf("derived=true against non-derived Vault key = (%+v, %v), want Healthy=false + ErrKMSConfigInvalid", st, err)
	}
}

func TestKMSEndpointAndSigV4_LowercaseHostNormalization(t *testing.T) {
	u, err := ValidateKMSEndpointURL("https://KMS.US-EAST-1.Example.COM:8443/", false, false)
	if err != nil {
		t.Fatalf("ValidateKMSEndpointURL: %v", err)
	}
	if u.Host != "kms.us-east-1.example.com:8443" {
		t.Fatalf("normalized Host = %q, want kms.us-east-1.example.com:8443", u.Host)
	}

	payload := []byte(`{"KeyId":"alias/controlhub"}`)
	ts := time.Date(2026, 12, 11, 18, 0, 0, 0, time.UTC)

	upperReq, _ := http.NewRequest(http.MethodPost, "https://KMS.US-EAST-1.AMAZONAWS.COM/", bytes.NewReader(payload))
	upperReq.Header.Set("Content-Type", "application/x-amz-json-1.1")
	upperReq.Header.Set("X-Amz-Target", "TrentService.DescribeKey")
	SignAWSKMSRequest(upperReq, payload, "AKIAEXAMPLE", "SECRETEXAMPLE", "", "us-east-1", ts)

	lowerReq, _ := http.NewRequest(http.MethodPost, "https://kms.us-east-1.amazonaws.com/", bytes.NewReader(payload))
	lowerReq.Header.Set("Content-Type", "application/x-amz-json-1.1")
	lowerReq.Header.Set("X-Amz-Target", "TrentService.DescribeKey")
	SignAWSKMSRequest(lowerReq, payload, "AKIAEXAMPLE", "SECRETEXAMPLE", "", "us-east-1", ts)

	if upperReq.Host != "kms.us-east-1.amazonaws.com" {
		t.Fatalf("upperReq.Host = %q, want lowercase", upperReq.Host)
	}
	if upperReq.Header.Get("Authorization") != lowerReq.Header.Get("Authorization") {
		t.Fatalf("SigV4 signature diverged on uppercase host:\nupper=%s\nlower=%s", upperReq.Header.Get("Authorization"), lowerReq.Header.Get("Authorization"))
	}
}
