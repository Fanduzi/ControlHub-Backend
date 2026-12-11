package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
)

type memoryAlertIntegrationRepo struct {
	nextID  uint64
	byID    map[uint64]*model.AlertIntegrationRecord
	byKey   map[string]*model.AlertIntegrationRecord
	inUseID map[uint64]bool
}

func newMemoryAlertIntegrationRepo() *memoryAlertIntegrationRepo {
	return &memoryAlertIntegrationRepo{
		nextID:  1,
		byID:    make(map[uint64]*model.AlertIntegrationRecord),
		byKey:   make(map[string]*model.AlertIntegrationRecord),
		inUseID: make(map[uint64]bool),
	}
}

func (m *memoryAlertIntegrationRepo) ListAlertIntegrations(context.Context) ([]model.AlertIntegration, error) {
	out := make([]model.AlertIntegration, 0, len(m.byID))
	for _, r := range m.byID {
		out = append(out, r.AlertIntegration)
	}
	return out, nil
}

func (m *memoryAlertIntegrationRepo) GetAlertIntegrationByID(_ context.Context, id uint64) (*model.AlertIntegration, error) {
	r, ok := m.byID[id]
	if !ok {
		return nil, ErrAlertIntegrationNotFound
	}
	cp := r.AlertIntegration
	return &cp, nil
}

func (m *memoryAlertIntegrationRepo) GetAlertIntegrationByKey(_ context.Context, key string) (*model.AlertIntegrationRecord, error) {
	r, ok := m.byKey[key]
	if !ok {
		return nil, ErrAlertIntegrationNotFound
	}
	cp := *r
	return &cp, nil
}

func (m *memoryAlertIntegrationRepo) CreateAlertIntegrationWithAudit(
	_ context.Context,
	actorUserID uint64,
	integrationKey string,
	req model.AlertIntegrationCreateRequest,
	secretSHA256 [32]byte,
	secretCiphertext string,
) (model.AlertIntegration, error) {
	if _, exists := m.byKey[integrationKey]; exists {
		return model.AlertIntegration{}, ErrAlertIntegrationKeyConflict
	}
	id := m.nextID
	m.nextID++
	hmacOn := req.HMACEnabled != nil && *req.HMACEnabled
	active := req.IsActive == nil || *req.IsActive
	maxP := model.AlertMaxPriorityP1
	if req.MaxPriority != nil {
		maxP = *req.MaxPriority
	}
	now := time.Now().UTC()
	rec := &model.AlertIntegrationRecord{
		AlertIntegration: model.AlertIntegration{
			ID:                   id,
			IntegrationKey:       integrationKey,
			Name:                 req.Name,
			Provider:             req.Provider,
			HMACEnabled:          hmacOn,
			ExternalSystem:       req.ExternalSystem,
			AllowedEnvironmentID: req.AllowedEnvironmentID,
			AllowedOwnerID:       req.AllowedOwnerID,
			DefaultEnvironmentID: req.DefaultEnvironmentID,
			DefaultTeamID:        req.DefaultTeamID,
			MaxPriority:          maxP,
			IsActive:             active,
			IntakePath:           model.AlertIntakePath(integrationKey),
			CreatedByUserID:      actorUserID,
			CreatedAt:            now,
			UpdatedAt:            now,
		},
		SecretSHA256:     secretSHA256,
		SecretCiphertext: secretCiphertext,
	}
	m.byID[id] = rec
	m.byKey[integrationKey] = rec
	return rec.AlertIntegration, nil
}

func (m *memoryAlertIntegrationRepo) UpdateAlertIntegrationWithAudit(_ context.Context, _ uint64, id uint64, req model.AlertIntegrationUpdateRequest) (model.AlertIntegration, error) {
	rec, ok := m.byID[id]
	if !ok {
		return model.AlertIntegration{}, ErrAlertIntegrationNotFound
	}
	if req.Name != nil {
		rec.Name = *req.Name
	}
	if req.HMACEnabled != nil {
		rec.HMACEnabled = *req.HMACEnabled
	}
	if req.IsActive != nil {
		rec.IsActive = *req.IsActive
	}
	return rec.AlertIntegration, nil
}

func (m *memoryAlertIntegrationRepo) DeleteAlertIntegrationWithAudit(_ context.Context, _ uint64, id uint64) error {
	rec, ok := m.byID[id]
	if !ok {
		return ErrAlertIntegrationNotFound
	}
	if m.inUseID[id] {
		return ErrAlertIntegrationInUse
	}
	delete(m.byID, id)
	delete(m.byKey, rec.IntegrationKey)
	return nil
}

func (m *memoryAlertIntegrationRepo) RotateAlertIntegrationSecretWithAudit(_ context.Context, _ uint64, id uint64, secretSHA256 [32]byte, secretCiphertext string) (model.AlertIntegration, error) {
	rec, ok := m.byID[id]
	if !ok {
		return model.AlertIntegration{}, ErrAlertIntegrationNotFound
	}
	rec.SecretSHA256 = secretSHA256
	rec.SecretCiphertext = secretCiphertext
	return rec.AlertIntegration, nil
}

type fixedTestClock struct{ now time.Time }

func (c fixedTestClock) Now() time.Time { return c.now }

func TestAlertIntegrationService_CreateVerifyRotateAndHMAC(t *testing.T) {
	repo := newMemoryAlertIntegrationRepo()
	kr, err := credvault.NewDerivedKeyring("unit-test-alert-keyring-secret", nil)
	if err != nil {
		t.Fatalf("NewDerivedKeyring: %v", err)
	}
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	svc := NewAlertIntegrationService(repo, kr, fixedTestClock{now: now})
	admin := AuthenticatedUser{ID: 1, Role: "admin"}

	hmacOn := true
	created, err := svc.Create(context.Background(), admin, model.AlertIntegrationCreateRequest{
		Name:        "Prod Alertmanager",
		Provider:    model.AlertProviderAlertmanager,
		HMACEnabled: &hmacOn,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(created.Integration.IntegrationKey) != model.AlertIntegrationKeyLen {
		t.Fatalf("integrationKey len = %d, want %d", len(created.Integration.IntegrationKey), model.AlertIntegrationKeyLen)
	}
	if !strings.HasPrefix(created.Secret, model.AlertIntegrationSecretPrefix) {
		t.Fatalf("secret = %q, want %q prefix", created.Secret, model.AlertIntegrationSecretPrefix)
	}
	if created.Integration.IntakePath != "/api/v1/alert-webhooks/"+created.Integration.IntegrationKey {
		t.Fatalf("intakePath = %q", created.Integration.IntakePath)
	}

	rawBody := []byte(`{"alerts":[{"status":"firing","labels":{"alertname":"HighCPU"}}]}`)
	sign := func(secret string, ts int64, body []byte) (string, string) {
		tsStr := strconv.FormatInt(ts, 10)
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write([]byte(tsStr))
		_, _ = mac.Write([]byte("."))
		_, _ = mac.Write(body)
		return tsStr, "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}

	// Valid Bearer + valid HMAC within +/-300s succeeds.
	ts, sig := sign(created.Secret, now.Unix()-120, rawBody)
	rec, err := svc.VerifySecret(context.Background(), created.Integration.IntegrationKey, created.Secret, ts, sig, rawBody)
	if err != nil || rec == nil || rec.ID != created.Integration.ID {
		t.Fatalf("VerifySecret valid = (%+v, %v), want integration %d", rec, err, created.Integration.ID)
	}

	// Stale timestamp (>300s) fails with uniform ErrAlertIngestUnauthorized.
	staleTS, staleSig := sign(created.Secret, now.Unix()-301, rawBody)
	if _, err := svc.VerifySecret(context.Background(), created.Integration.IntegrationKey, created.Secret, staleTS, staleSig, rawBody); !errors.Is(err, ErrAlertIngestUnauthorized) {
		t.Fatalf("stale HMAC err = %v, want ErrAlertIngestUnauthorized", err)
	}

	// Tampered body fails with ErrAlertIngestUnauthorized.
	if _, err := svc.VerifySecret(context.Background(), created.Integration.IntegrationKey, created.Secret, ts, sig, []byte(`{"alerts":[]}`)); !errors.Is(err, ErrAlertIngestUnauthorized) {
		t.Fatalf("tampered body err = %v, want ErrAlertIngestUnauthorized", err)
	}

	// ControlHub machine token prefix chmp_ always fails with uniform 401.
	if _, err := svc.VerifySecret(context.Background(), created.Integration.IntegrationKey, "chmp_fake.token", ts, sig, rawBody); !errors.Is(err, ErrAlertIngestUnauthorized) {
		t.Fatalf("chmp_ token err = %v, want ErrAlertIngestUnauthorized", err)
	}

	// Unknown / malformed integration key collapses to uniform ErrAlertIngestUnauthorized (never 404).
	if _, err := svc.VerifySecret(context.Background(), "not-a-valid-key", created.Secret, ts, sig, rawBody); !errors.Is(err, ErrAlertIngestUnauthorized) {
		t.Fatalf("malformed key err = %v, want ErrAlertIngestUnauthorized", err)
	}
	if _, err := svc.VerifySecret(context.Background(), strings.Repeat("Z", 43), created.Secret, ts, sig, rawBody); !errors.Is(err, ErrAlertIngestUnauthorized) {
		t.Fatalf("unknown key err = %v, want ErrAlertIngestUnauthorized", err)
	}

	// Secret rotation immediately invalidates the old secret and accepts the new one.
	rotated, err := svc.RotateSecret(context.Background(), admin, created.Integration.ID)
	if err != nil {
		t.Fatalf("RotateSecret: %v", err)
	}
	if rotated.Secret == created.Secret || !strings.HasPrefix(rotated.Secret, model.AlertIntegrationSecretPrefix) {
		t.Fatalf("rotated secret invalid: %q", rotated.Secret)
	}
	if _, err := svc.VerifySecret(context.Background(), created.Integration.IntegrationKey, created.Secret, ts, sig, rawBody); !errors.Is(err, ErrAlertIngestUnauthorized) {
		t.Fatalf("old secret after rotation err = %v, want ErrAlertIngestUnauthorized", err)
	}
	newTS, newSig := sign(rotated.Secret, now.Unix(), rawBody)
	if _, err := svc.VerifySecret(context.Background(), created.Integration.IntegrationKey, rotated.Secret, newTS, newSig, rawBody); err != nil {
		t.Fatalf("new secret after rotation failed: %v", err)
	}

	// Disabled integration collapses to uniform ErrAlertIngestUnauthorized.
	inactive := false
	if _, err := svc.Update(context.Background(), admin, created.Integration.ID, model.AlertIntegrationUpdateRequest{IsActive: &inactive}); err != nil {
		t.Fatalf("disable integration: %v", err)
	}
	if _, err := svc.VerifySecret(context.Background(), created.Integration.IntegrationKey, rotated.Secret, newTS, newSig, rawBody); !errors.Is(err, ErrAlertIngestUnauthorized) {
		t.Fatalf("disabled integration err = %v, want ErrAlertIngestUnauthorized", err)
	}

	// [P1-1]: verifySecretDetailed distinguishes unknown/malformed keys from known keys
	// solely for bounded rate-limit keying while returning identical uniform 401.
	if _, known, err := svc.verifySecretDetailed(context.Background(), "not-a-valid-key", rotated.Secret, newTS, newSig, rawBody); known || !errors.Is(err, ErrAlertIngestUnauthorized) {
		t.Fatalf("malformed key verifySecretDetailed = (known=%v, err=%v), want (false, ErrAlertIngestUnauthorized)", known, err)
	}
	if _, known, err := svc.verifySecretDetailed(context.Background(), strings.Repeat("Z", 43), rotated.Secret, newTS, newSig, rawBody); known || !errors.Is(err, ErrAlertIngestUnauthorized) {
		t.Fatalf("unknown key verifySecretDetailed = (known=%v, err=%v), want (false, ErrAlertIngestUnauthorized)", known, err)
	}
	if _, known, err := svc.verifySecretDetailed(context.Background(), created.Integration.IntegrationKey, "wrong-secret", "", "", rawBody); !known || !errors.Is(err, ErrAlertIngestUnauthorized) {
		t.Fatalf("known disabled key verifySecretDetailed = (known=%v, err=%v), want (true, ErrAlertIngestUnauthorized)", known, err)
	}
}

func TestComputeIncidentGroupKeyAndStormGroupIncludeScope(t *testing.T) {
	u64 := func(v uint64) *uint64 { return &v }
	alert := NormalizedAlert{
		GroupKeySeed:      `{}:{alertname="HighErrorRate"}`,
		RuleKey:           []byte("HighErrorRate"),
		FingerprintSHA256: sha256.Sum256([]byte("fp-1")),
	}
	baseCorr := AlertCorrelation{
		ResourceID:         u64(100),
		ScopeEnvironmentID: u64(1),
		ScopeOwnerID:       u64(10),
		OwningTeamID:       u64(20),
	}

	baseKey := computeIncidentGroupKeySHA256(7, baseCorr, alert)
	variants := []struct {
		name  string
		intID uint64
		corr  AlertCorrelation
	}{
		{"different integration", 8, baseCorr},
		{"different environment", 7, AlertCorrelation{ResourceID: u64(100), ScopeEnvironmentID: u64(2), ScopeOwnerID: u64(10), OwningTeamID: u64(20)}},
		{"different owner", 7, AlertCorrelation{ResourceID: u64(100), ScopeEnvironmentID: u64(1), ScopeOwnerID: u64(11), OwningTeamID: u64(20)}},
		{"different team", 7, AlertCorrelation{ResourceID: u64(100), ScopeEnvironmentID: u64(1), ScopeOwnerID: u64(10), OwningTeamID: u64(21)}},
		{"different resource", 7, AlertCorrelation{ResourceID: u64(101), ScopeEnvironmentID: u64(1), ScopeOwnerID: u64(10), OwningTeamID: u64(20)}},
		{"uncorrelated", 7, AlertCorrelation{}},
	}
	for _, tc := range variants {
		if got := computeIncidentGroupKeySHA256(tc.intID, tc.corr, alert); got == baseKey {
			t.Fatalf("computeIncidentGroupKeySHA256 collided with base key for %s despite shared GroupKeySeed", tc.name)
		}
	}

	baseStorm := computeStormGroupSHA256(7, baseCorr)
	if got := computeStormGroupSHA256(7, AlertCorrelation{ScopeEnvironmentID: u64(1), ScopeOwnerID: u64(10), OwningTeamID: u64(21)}); got == baseStorm {
		t.Fatal("computeStormGroupSHA256 collided across teams")
	}
	if got := computeStormGroupSHA256(7, AlertCorrelation{ScopeEnvironmentID: u64(2), ScopeOwnerID: u64(10), OwningTeamID: u64(20)}); got == baseStorm {
		t.Fatal("computeStormGroupSHA256 collided across environments")
	}
	if got := computeStormGroupSHA256(7, AlertCorrelation{ScopeEnvironmentID: u64(1), ScopeOwnerID: u64(11), OwningTeamID: u64(20)}); got == baseStorm {
		t.Fatal("computeStormGroupSHA256 collided across owners")
	}
}

func TestFailedAuthIPRateLimitKey_IPv6Slash64Bucketing(t *testing.T) {
	k1 := failedAuthIPRateLimitKey("[2001:db8:abcd:1234::1]:44321")
	k2 := failedAuthIPRateLimitKey("2001:db8:abcd:1234:ffff:ffff:ffff:9999")
	kOther64 := failedAuthIPRateLimitKey("2001:db8:abcd:1235::1")
	if k1 != k2 {
		t.Fatalf("same IPv6 /64 produced different buckets: %q vs %q", k1, k2)
	}
	if k1 == kOther64 {
		t.Fatalf("distinct IPv6 /64 prefixes collided: %q", k1)
	}
	v4 := failedAuthIPRateLimitKey("192.0.2.5:12345")
	v4Mapped := failedAuthIPRateLimitKey("::ffff:192.0.2.5")
	if v4 != v4Mapped {
		t.Fatalf("IPv4 and IPv4-mapped IPv6 produced different buckets: %q vs %q", v4, v4Mapped)
	}
}
