package service

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
)

type memoryCredentialSecretStore struct {
	mu      sync.Mutex
	records map[string]model.QueryCredentialSecretRecord
	getErr  error
	listErr error
	upErr   error
	delErr  error
}

func newMemoryCredentialSecretStore() *memoryCredentialSecretStore {
	return &memoryCredentialSecretStore{
		records: map[string]model.QueryCredentialSecretRecord{},
	}
}

func (m *memoryCredentialSecretStore) GetSecretByRef(_ context.Context, ref string) (model.QueryCredentialSecretRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getErr != nil {
		return model.QueryCredentialSecretRecord{}, m.getErr
	}
	rec, ok := m.records[ref]
	if !ok {
		return model.QueryCredentialSecretRecord{}, ErrQueryCredentialSecretNotFound
	}
	return rec, nil
}

func (m *memoryCredentialSecretStore) ListSecretSummaries(_ context.Context) ([]model.QueryCredentialSecretSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.listErr != nil {
		return nil, m.listErr
	}
	out := make([]model.QueryCredentialSecretSummary, 0, len(m.records))
	for _, rec := range m.records {
		out = append(out, model.QueryCredentialSecretSummary{
			CredentialRef:   rec.CredentialRef,
			KeyID:           rec.KeyID,
			UpdatedByUserID: rec.UpdatedByUserID,
			RotatedAt:       rec.RotatedAt,
			CreatedAt:       rec.CreatedAt,
			UpdatedAt:       rec.UpdatedAt,
		})
	}
	return out, nil
}

func (m *memoryCredentialSecretStore) UpsertSecretWithAudit(_ context.Context, ref, keyID, ciphertext string, actorUserID uint64) (model.QueryCredentialSecretSummary, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.upErr != nil {
		return model.QueryCredentialSecretSummary{}, false, m.upErr
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	existing, exists := m.records[ref]
	created := !exists
	createdAt := now
	if exists {
		createdAt = existing.CreatedAt
	}
	rec := model.QueryCredentialSecretRecord{
		ID:              uint64(len(m.records) + 1),
		CredentialRef:   ref,
		KeyID:           keyID,
		DSNCiphertext:   ciphertext,
		UpdatedByUserID: actorUserID,
		RotatedAt:       now,
		CreatedAt:       createdAt,
		UpdatedAt:       now,
	}
	m.records[ref] = rec
	return model.QueryCredentialSecretSummary{
		CredentialRef:   rec.CredentialRef,
		KeyID:           rec.KeyID,
		UpdatedByUserID: rec.UpdatedByUserID,
		RotatedAt:       rec.RotatedAt,
		CreatedAt:       rec.CreatedAt,
		UpdatedAt:       rec.UpdatedAt,
	}, created, nil
}

func (m *memoryCredentialSecretStore) DeleteSecretWithAudit(_ context.Context, ref string, _ uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.delErr != nil {
		return m.delErr
	}
	if _, ok := m.records[ref]; !ok {
		return ErrQueryCredentialSecretNotFound
	}
	delete(m.records, ref)
	return nil
}

func (m *memoryCredentialSecretStore) RewrapSecretsWithAudit(
	_ context.Context,
	primaryKeyID string,
	actorUserID uint64,
	rewrap QueryCredentialSecretRewrapFunc,
) (model.QueryCredentialSecretRewrapResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	res := model.QueryCredentialSecretRewrapResult{
		PrimaryKeyID: primaryKeyID,
		TotalCount:   len(m.records),
	}
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	updated := make(map[string]model.QueryCredentialSecretRecord, len(m.records))
	for ref, rec := range m.records {
		newKeyID, newCT, didRewrap, err := rewrap(rec)
		if err != nil {
			return model.QueryCredentialSecretRewrapResult{}, err
		}
		if !didRewrap {
			res.SkippedCount++
			updated[ref] = rec
			continue
		}
		rec.KeyID = newKeyID
		rec.DSNCiphertext = newCT
		if actorUserID > 0 {
			rec.UpdatedByUserID = actorUserID
		}
		rec.RotatedAt = now
		updated[ref] = rec
		res.RewrappedCount++
	}
	m.records = updated
	return res, nil
}

type recordingPoolInvalidator struct {
	calls int
}

func (r *recordingPoolInvalidator) InvalidateAll() {
	r.calls++
}

type recordingWebhookEmitter struct {
	events []model.GovernanceWebhookEvent
}

func (r *recordingWebhookEmitter) Emit(ev model.GovernanceWebhookEvent) {
	r.events = append(r.events, ev)
}

func TestCompositeCredentialResolver_PrecedenceFallbackAndFailClosed(t *testing.T) {
	ctx := context.Background()
	k1 := bytes.Repeat([]byte{0x11}, credvault.KeySizeBytes)
	k2 := bytes.Repeat([]byte{0x22}, credvault.KeySizeBytes)

	oldRing, err := credvault.NewKeyring("k1", k1, nil)
	if err != nil {
		t.Fatalf("oldRing: %v", err)
	}
	rotatedRing, err := credvault.NewKeyring("k2", k2, map[string][]byte{"k1": k1})
	if err != nil {
		t.Fatalf("rotatedRing: %v", err)
	}

	store := newMemoryCredentialSecretStore()
	envValues := map[string]string{
		"CONTROLHUB_QUERY_CREDENTIAL_ORDER_MYSQL_RO": "env_user:env_pass@tcp(db.internal:3306)/orders",
		"CONTROLHUB_QUERY_CREDENTIAL_ENV_ONLY_RO":    "env_only:pw@tcp(db.internal:3306)/envdb",
	}
	envResolver := NewEnvCredentialResolverWithLookup(func(key string) string { return envValues[key] })
	resolver := NewCompositeCredentialResolver(store, rotatedRing, envResolver)

	// Invalid ref fails closed.
	if _, err := resolver.Resolve(ctx, "bad-ref"); err == nil {
		t.Fatal("invalid ref must fail closed")
	}
	if src := resolver.InspectSecretSource(ctx, "bad-ref"); src != model.QueryCredentialSecretSourceUnconfigured {
		t.Fatalf("invalid ref source = %q, want unconfigured", src)
	}

	// Unconfigured ref fails closed.
	if _, err := resolver.Resolve(ctx, "MISSING_REF"); err == nil {
		t.Fatal("missing ref must fail")
	}
	if src := resolver.InspectSecretSource(ctx, "MISSING_REF"); src != model.QueryCredentialSecretSourceUnconfigured {
		t.Fatalf("missing ref source = %q, want unconfigured", src)
	}

	// Env fallback when no managed row exists.
	gotEnv, err := resolver.Resolve(ctx, "ENV_ONLY_RO")
	if err != nil || gotEnv != envValues["CONTROLHUB_QUERY_CREDENTIAL_ENV_ONLY_RO"] {
		t.Fatalf("env fallback Resolve = (%q, %v)", gotEnv, err)
	}
	if src := resolver.InspectSecretSource(ctx, "ENV_ONLY_RO"); src != model.QueryCredentialSecretSourceEnv {
		t.Fatalf("env-only source = %q, want env", src)
	}

	// Managed secret encrypted with legacy key k1 takes precedence over env fallback!
	managedDSN := "managed_user:managed_pass@tcp(db.internal:3306)/orders"
	ct, kid, err := oldRing.Encrypt("ORDER_MYSQL_RO", managedDSN)
	if err != nil {
		t.Fatalf("oldRing.Encrypt: %v", err)
	}
	store.records["ORDER_MYSQL_RO"] = model.QueryCredentialSecretRecord{
		CredentialRef: "ORDER_MYSQL_RO",
		KeyID:         kid,
		DSNCiphertext: ct,
	}

	gotManaged, err := resolver.Resolve(ctx, "ORDER_MYSQL_RO")
	if err != nil || gotManaged != managedDSN {
		t.Fatalf("managed precedence Resolve = (%q, %v), want %q", gotManaged, err, managedDSN)
	}
	if src := resolver.InspectSecretSource(ctx, "ORDER_MYSQL_RO"); src != model.QueryCredentialSecretSourceManaged {
		t.Fatalf("managed source = %q, want managed", src)
	}

	// Cross-ref transplanted ciphertext fails closed and does NOT silently fall back to env!
	store.records["ENV_ONLY_RO"] = model.QueryCredentialSecretRecord{
		CredentialRef: "ENV_ONLY_RO",
		KeyID:         kid,
		DSNCiphertext: ct, // encrypted for ORDER_MYSQL_RO, transplanted to ENV_ONLY_RO
	}
	if dsn, err := resolver.Resolve(ctx, "ENV_ONLY_RO"); err == nil || dsn != "" {
		t.Fatalf("transplanted ciphertext must fail closed, got (%q, %v)", dsn, err)
	} else if strings.Contains(err.Error(), "managed_pass") || strings.Contains(err.Error(), "env_only") {
		t.Fatalf("error leaked secret: %v", err)
	}
	if src := resolver.InspectSecretSource(ctx, "ENV_ONLY_RO"); src != model.QueryCredentialSecretSourceUnconfigured {
		t.Fatalf("corrupt managed row source = %q, want unconfigured", src)
	}

	// Verify QueryCredentialService surfaces secretSource accurately on GetStatus & GetStatusesBatch.
	credMetaStore := newFakeCredentialStore()
	credMetaStore.metadata[credentialStoreKey{credentialTargetID, ""}] = credentialMeta("ORDER_MYSQL_RO", true, model.QueryEnvPolicyNonProdOnly)
	credSvc := NewQueryCredentialService(
		fakeTargetRepo{targets: []model.QueryTarget{credentialTarget("mysql", "db.internal", 3306, "staging")}},
		credMetaStore,
		resolver,
	)
	status, err := credSvc.GetStatus(ctx, credentialTargetID, "")
	if err != nil {
		t.Fatalf("GetStatus: %v", err)
	}
	if status.RuntimeStatus != model.QueryCredentialRuntimeSecretResolved || status.SecretSource != model.QueryCredentialSecretSourceManaged {
		t.Fatalf("status = %+v, want secret_resolved + secretSource=managed", status)
	}
	batch, err := credSvc.GetStatusesBatch(ctx, []uint64{credentialTargetID})
	if err != nil || len(batch.Items) != 1 || batch.Items[0].SecretSource != model.QueryCredentialSecretSourceManaged {
		t.Fatalf("batch = %+v err=%v, want secretSource=managed", batch, err)
	}
}

func TestQueryCredentialSecretService_LifecycleValidationInvalidationAndWebhook(t *testing.T) {
	ctx := context.Background()
	kr, err := credvault.NewKeyring("k-primary", bytes.Repeat([]byte{0x77}, credvault.KeySizeBytes), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	store := newMemoryCredentialSecretStore()
	env := NewEnvCredentialResolverWithLookup(func(key string) string {
		if key == "CONTROLHUB_QUERY_CREDENTIAL_ORDER_MYSQL_RO" {
			return "env:fallback@tcp(127.0.0.1:3306)/orders"
		}
		return ""
	})
	pools := &recordingPoolInvalidator{}
	webhooks := &recordingWebhookEmitter{}
	fixedNow := time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC)
	svc := NewQueryCredentialSecretService(store, kr, env, pools, &fakePoolClock{now: fixedNow}).
		WithWebhookEmitter(webhooks)

	const dsnV1 = "ro_user:v1-secret-pass@tcp(10.0.0.1:3306)/orders"
	const dsnV2 = "ro_user:v2-rotated-pass@tcp(10.0.0.1:3306)/orders"

	// Non-admin refused.
	if _, _, err := svc.Upsert(ctx, viewerActor(), "ORDER_MYSQL_RO", model.QueryCredentialSecretUpsertInput{DSN: dsnV1}); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("non-admin Upsert err = %v, want ErrQueryCredentialForbidden", err)
	}
	if err := svc.Delete(ctx, viewerActor(), "ORDER_MYSQL_RO"); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("non-admin Delete err = %v, want ErrQueryCredentialForbidden", err)
	}
	if pools.calls != 0 || len(webhooks.events) != 0 {
		t.Fatalf("rejected non-admin calls must have zero side effects: pools=%d webhooks=%d", pools.calls, len(webhooks.events))
	}

	// Validation rejects bad ref, empty DSN, control chars, oversized DSN without echoing secret.
	if _, _, err := svc.Upsert(ctx, adminActor(), "lowercase_bad", model.QueryCredentialSecretUpsertInput{DSN: dsnV1}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("invalid ref err = %v, want ErrValidationFailed", err)
	}
	for _, badDSN := range []string{
		"",
		"   ",
		"ro:bad-secret-line1\nline2@tcp(10.0.0.1:3306)/orders",
		"ro:bad-secret-cr\r@tcp(10.0.0.1:3306)/orders",
		"ro:bad-secret-nul\x00@tcp(10.0.0.1:3306)/orders",
		strings.Repeat("a", model.MaxQueryCredentialSecretDSNBytes+1),
	} {
		if _, _, err := svc.Upsert(ctx, adminActor(), "ORDER_MYSQL_RO", model.QueryCredentialSecretUpsertInput{DSN: badDSN}); !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("bad DSN len=%d err = %v, want ErrValidationFailed", len(badDSN), err)
		} else if strings.Contains(err.Error(), "bad-secret") {
			t.Fatalf("validation error leaked DSN: %v", err)
		}
	}

	// Create secret -> encrypts, invalidates pools, emits credential.rotated (action=created).
	createdSummary, created, err := svc.Upsert(ctx, adminActor(), "ORDER_MYSQL_RO", model.QueryCredentialSecretUpsertInput{DSN: dsnV1})
	if err != nil {
		t.Fatalf("Upsert create: %v", err)
	}
	if !created || createdSummary.CredentialRef != "ORDER_MYSQL_RO" || createdSummary.KeyID != "k-primary" || !createdSummary.HasEnvFallback {
		t.Fatalf("unexpected create summary: created=%v summary=%+v", created, createdSummary)
	}
	if pools.calls != 1 {
		t.Fatalf("pools.InvalidateAll calls = %d, want 1", pools.calls)
	}
	if len(webhooks.events) != 1 || webhooks.events[0].EventType != model.GovernanceWebhookEventCredentialRotated {
		t.Fatalf("unexpected webhook events: %+v", webhooks.events)
	}
	if webhooks.events[0].Summary["action"] != "created" || webhooks.events[0].Summary["credentialRef"] != "ORDER_MYSQL_RO" || webhooks.events[0].Summary["keyId"] != "k-primary" {
		t.Fatalf("unexpected create webhook summary: %+v", webhooks.events[0].Summary)
	}
	storedRec := store.records["ORDER_MYSQL_RO"]
	if strings.Contains(storedRec.DSNCiphertext, "v1-secret-pass") || !strings.HasPrefix(storedRec.DSNCiphertext, "cv1.k-primary.") {
		t.Fatalf("stored ciphertext must be encrypted cv1 envelope, got %q", storedRec.DSNCiphertext)
	}

	// Rotate secret -> re-encrypts, invalidates pools, emits credential.rotated (action=rotated).
	rotatedSummary, created, err := svc.Upsert(ctx, adminActor(), "ORDER_MYSQL_RO", model.QueryCredentialSecretUpsertInput{DSN: dsnV2})
	if err != nil {
		t.Fatalf("Upsert rotate: %v", err)
	}
	if created || rotatedSummary.CredentialRef != "ORDER_MYSQL_RO" {
		t.Fatalf("unexpected rotate result: created=%v summary=%+v", created, rotatedSummary)
	}
	if pools.calls != 2 {
		t.Fatalf("pools.InvalidateAll calls after rotate = %d, want 2", pools.calls)
	}
	if len(webhooks.events) != 2 || webhooks.events[1].Summary["action"] != "rotated" {
		t.Fatalf("expected rotated webhook event, got %+v", webhooks.events)
	}

	// List reports metadata with hasEnvFallback.
	items, err := svc.List(ctx)
	if err != nil || len(items) != 1 || !items[0].HasEnvFallback {
		t.Fatalf("List = (%+v, %v)", items, err)
	}

	// Delete missing returns ErrQueryCredentialSecretNotFound without pool invalidation.
	if err := svc.Delete(ctx, adminActor(), "NO_SUCH_REF"); !errors.Is(err, ErrQueryCredentialSecretNotFound) {
		t.Fatalf("delete missing err = %v, want ErrQueryCredentialSecretNotFound", err)
	}
	if pools.calls != 2 {
		t.Fatalf("failed delete must not invalidate pools: calls=%d", pools.calls)
	}

	// Delete existing removes row and invalidates pools.
	if err := svc.Delete(ctx, adminActor(), "ORDER_MYSQL_RO"); err != nil {
		t.Fatalf("Delete existing: %v", err)
	}
	if pools.calls != 3 {
		t.Fatalf("pools.InvalidateAll calls after delete = %d, want 3", pools.calls)
	}
}

func TestQueryCredentialSecretService_RewrapAll(t *testing.T) {
	ctx := context.Background()
	oldKey := bytes.Repeat([]byte{0x11}, credvault.KeySizeBytes)
	newKey := bytes.Repeat([]byte{0x22}, credvault.KeySizeBytes)
	oldRing, err := credvault.NewKeyring("k1", oldKey, nil)
	if err != nil {
		t.Fatalf("oldRing: %v", err)
	}
	rotatedRing, err := credvault.NewKeyring("k2", newKey, map[string][]byte{"k1": oldKey})
	if err != nil {
		t.Fatalf("rotatedRing: %v", err)
	}

	store := newMemoryCredentialSecretStore()
	const legacyDSN = "ro:legacy-secret-pw@tcp(db1.internal:3306)/orders"
	const currentDSN = "ro:current-secret-pw@tcp(db2.internal:3306)/billing"
	ctOld, _, err := oldRing.Encrypt("ORDERS_RO", legacyDSN)
	if err != nil {
		t.Fatalf("old Encrypt: %v", err)
	}
	ctNew, _, err := rotatedRing.Encrypt("BILLING_RO", currentDSN)
	if err != nil {
		t.Fatalf("new Encrypt: %v", err)
	}
	store.records["ORDERS_RO"] = model.QueryCredentialSecretRecord{
		ID: 1, CredentialRef: "ORDERS_RO", KeyID: "k1", DSNCiphertext: ctOld, UpdatedByUserID: 1,
	}
	store.records["BILLING_RO"] = model.QueryCredentialSecretRecord{
		ID: 2, CredentialRef: "BILLING_RO", KeyID: "k2", DSNCiphertext: ctNew, UpdatedByUserID: 1,
	}

	svc := NewQueryCredentialSecretService(store, rotatedRing, nil, nil, nil)

	// Non-admin refused.
	if _, err := svc.RewrapAll(ctx, viewerActor()); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("non-admin RewrapAll err = %v, want ErrQueryCredentialForbidden", err)
	}

	// Admin rewraps legacy row, skips already-primary row.
	res, err := svc.RewrapAll(ctx, adminActor())
	if err != nil {
		t.Fatalf("RewrapAll: %v", err)
	}
	if res.PrimaryKeyID != "k2" || res.TotalCount != 2 || res.RewrappedCount != 1 || res.SkippedCount != 1 {
		t.Fatalf("RewrapAll result = %+v, want primary=k2 total=2 rewrapped=1 skipped=1", res)
	}
	if store.records["ORDERS_RO"].KeyID != "k2" || !strings.HasPrefix(store.records["ORDERS_RO"].DSNCiphertext, "cv1.k2.") {
		t.Fatalf("ORDERS_RO not rewrapped under k2: %+v", store.records["ORDERS_RO"])
	}

	// Retiring legacy key k1 now decrypts both secrets cleanly!
	primaryOnly, err := credvault.NewKeyring("k2", newKey, nil)
	if err != nil {
		t.Fatalf("primaryOnly: %v", err)
	}
	gotLegacy, err := primaryOnly.Decrypt("ORDERS_RO", store.records["ORDERS_RO"].DSNCiphertext)
	if err != nil || gotLegacy != legacyDSN {
		t.Fatalf("Decrypt rewrapped ORDERS_RO = (%q, %v)", gotLegacy, err)
	}

	// Second run is a no-op (rewrapped=0, skipped=2).
	res2, err := svc.RewrapAll(ctx, adminActor())
	if err != nil {
		t.Fatalf("second RewrapAll: %v", err)
	}
	if res2.RewrappedCount != 0 || res2.SkippedCount != 2 || res2.TotalCount != 2 {
		t.Fatalf("second RewrapAll = %+v, want rewrapped=0 skipped=2", res2)
	}
}
