package service

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
)

type memoryWorkbookConfigStore struct {
	rows    map[uint64]model.WorkbookEngineConfig
	listErr error
}

func (m *memoryWorkbookConfigStore) ListWorkbookEngineConfigs(context.Context) ([]model.WorkbookEngineConfig, error) {
	out := make([]model.WorkbookEngineConfig, 0, len(m.rows))
	for _, r := range m.rows {
		out = append(out, r)
	}
	return out, nil
}

func (m *memoryWorkbookConfigStore) GetWorkbookEngineConfig(_ context.Context, id uint64) (model.WorkbookEngineConfig, error) {
	r, ok := m.rows[id]
	if !ok {
		return model.WorkbookEngineConfig{}, ErrWorkbookEngineConfigNotFound
	}
	return r, nil
}

func (m *memoryWorkbookConfigStore) ListWorkbookEngineConfigsByEngine(_ context.Context, engine model.WorkbookEngineType) ([]model.WorkbookEngineConfig, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	var out []model.WorkbookEngineConfig
	for _, r := range m.rows {
		if r.Engine == engine {
			out = append(out, r)
		}
	}
	return out, nil
}

func (m *memoryWorkbookConfigStore) UpsertWorkbookEngineConfigWithAudit(_ context.Context, rec model.WorkbookEngineConfig, actorUserID uint64) (model.WorkbookEngineConfig, bool, error) {
	if m.rows == nil {
		m.rows = make(map[uint64]model.WorkbookEngineConfig)
	}
	prev, exists := m.rows[rec.ResourceID]
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	uid := actorUserID
	rec.UpdatedByUserID = &uid
	rec.ResourceName = "db-target"
	rec.EnvironmentName = "Production"
	rec.EnvironmentSlug = "prod"
	if exists {
		rec.Version = prev.Version + 1
	} else {
		rec.Version = 1
	}
	rec.CreatedAt = now
	rec.UpdatedAt = now
	m.rows[rec.ResourceID] = rec
	return rec, !exists, nil
}

func (m *memoryWorkbookConfigStore) DeleteWorkbookEngineConfigWithAudit(_ context.Context, id uint64, _ uint64) error {
	if _, ok := m.rows[id]; !ok {
		return ErrWorkbookEngineConfigNotFound
	}
	delete(m.rows, id)
	return nil
}

type stubWorkbookResourceReader struct {
	resources map[uint64]*model.Resource
}

func (s stubWorkbookResourceReader) GetResourceContext(_ context.Context, id uint64) (*model.Resource, error) {
	r, ok := s.resources[id]
	if !ok {
		return nil, ErrResourceNotFound
	}
	return r, nil
}

type fakePoolInvalidator struct{ calls int }

func (f *fakePoolInvalidator) InvalidateAll() { f.calls++ }

type memoryManagedSecretReader struct {
	recs map[string]model.QueryCredentialSecretRecord
}

func (m memoryManagedSecretReader) GetSecretByRef(_ context.Context, ref string) (model.QueryCredentialSecretRecord, error) {
	rec, ok := m.recs[ref]
	if !ok {
		return model.QueryCredentialSecretRecord{}, sql.ErrNoRows
	}
	return rec, nil
}

func TestWorkbookEngineConfigService_CRUDValidationVaultSourceAndPoolInvalidation(t *testing.T) {
	kr, err := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x42}, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	ct, keyID, err := kr.Encrypt("REDIS_PROD_RO", "rediss://ro_user:vault-pass@127.0.0.1:6379/0")
	if err != nil {
		t.Fatal(err)
	}
	resolver := NewCompositeCredentialResolver(
		memoryManagedSecretReader{recs: map[string]model.QueryCredentialSecretRecord{
			"REDIS_PROD_RO": {CredentialRef: "REDIS_PROD_RO", KeyID: keyID, DSNCiphertext: ct},
		}},
		kr,
		NewEnvCredentialResolverWithLookup(func(k string) string {
			if k == "CONTROLHUB_QUERY_CREDENTIAL_REDIS_ENV_RO" {
				return "rediss://ro_user:env-pass@127.0.0.1:6379/0"
			}
			return ""
		}),
	)

	archivedAt := time.Now().UTC()
	resources := stubWorkbookResourceReader{resources: map[uint64]*model.Resource{
		10: {ID: 10, ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "redis", Name: "redis-prod-01"},
		11: {ID: 11, ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "mysql", Name: "mysql-prod-01"},
		12: {ID: 12, ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "orders-api"},
		13: {ID: 13, ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "redis", Name: "redis-old", ArchivedAt: &archivedAt},
	}}
	store := &memoryWorkbookConfigStore{}
	pools := &fakePoolInvalidator{}
	svc := NewWorkbookEngineConfigService(store, resources, resolver, pools)

	admin := AuthenticatedUser{ID: 1, Role: "admin"}
	editor := AuthenticatedUser{ID: 7, Role: "editor"}
	validCfg := json.RawMessage(`{"address":"127.0.0.1:6379","user":"ro_user","users":[1],"keys":{"order:1":"raw_copy_allowed"}}`)

	// Non-admin rejected.
	if _, _, err := svc.Upsert(context.Background(), editor, 10, model.WorkbookEngineConfigUpsertInput{
		Engine: model.WorkbookEngineTypeRedis, CredentialRef: "REDIS_PROD_RO", EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments, Enabled: true, Config: validCfg,
	}); !errors.Is(err, ErrWorkbookEngineConfigForbidden) {
		t.Fatalf("editor upsert err = %v, want ErrWorkbookEngineConfigForbidden", err)
	}

	// Missing, archived, wrong type, and wrong subtype rejected.
	if _, _, err := svc.Upsert(context.Background(), admin, 999, model.WorkbookEngineConfigUpsertInput{
		Engine: model.WorkbookEngineTypeRedis, CredentialRef: "REDIS_PROD_RO", EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments, Enabled: true, Config: validCfg,
	}); !errors.Is(err, ErrResourceNotFound) {
		t.Fatalf("missing resource err = %v, want ErrResourceNotFound", err)
	}
	if _, _, err := svc.Upsert(context.Background(), admin, 13, model.WorkbookEngineConfigUpsertInput{
		Engine: model.WorkbookEngineTypeRedis, CredentialRef: "REDIS_PROD_RO", EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments, Enabled: true, Config: validCfg,
	}); !errors.Is(err, ErrResourceArchived) {
		t.Fatalf("archived resource err = %v, want ErrResourceArchived", err)
	}
	if _, _, err := svc.Upsert(context.Background(), admin, 12, model.WorkbookEngineConfigUpsertInput{
		Engine: model.WorkbookEngineTypeRedis, CredentialRef: "REDIS_PROD_RO", EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments, Enabled: true, Config: validCfg,
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("non-database resource err = %v, want ErrValidationFailed", err)
	}
	if _, _, err := svc.Upsert(context.Background(), admin, 11, model.WorkbookEngineConfigUpsertInput{
		Engine: model.WorkbookEngineTypeRedis, CredentialRef: "REDIS_PROD_RO", EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments, Enabled: true, Config: validCfg,
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("mismatched subtype err = %v, want ErrValidationFailed", err)
	}

	// Valid upsert resolves secretSource=managed, version=1, and invalidates pools.
	summary, created, err := svc.Upsert(context.Background(), admin, 10, model.WorkbookEngineConfigUpsertInput{
		Engine: model.WorkbookEngineTypeRedis, CredentialRef: "REDIS_PROD_RO", EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments, Enabled: true, Config: validCfg,
	})
	if err != nil || !created || summary.Version != 1 || summary.SecretSource != model.QueryCredentialSecretSourceManaged || pools.calls != 1 {
		t.Fatalf("upsert managed = (%+v, created=%v, err=%v, pools=%d)", summary, created, err, pools.calls)
	}

	// Update to env-backed ref bumps version 1 -> 2, switches secretSource=env, and invalidates pools again.
	summary, created, err = svc.Upsert(context.Background(), admin, 10, model.WorkbookEngineConfigUpsertInput{
		Engine: model.WorkbookEngineTypeRedis, CredentialRef: "REDIS_ENV_RO", EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly, Enabled: true, Config: validCfg,
	})
	if err != nil || created || summary.Version != 2 || summary.SecretSource != model.QueryCredentialSecretSourceEnv || pools.calls != 2 {
		t.Fatalf("upsert env = (%+v, created=%v, err=%v, pools=%d)", summary, created, err, pools.calls)
	}

	// Delete removes config and invalidates pools.
	if err := svc.Delete(context.Background(), admin, 10); err != nil || pools.calls != 3 {
		t.Fatalf("delete = (err=%v, pools=%d)", err, pools.calls)
	}
	if _, err := svc.Get(context.Background(), 10); !errors.Is(err, ErrWorkbookEngineConfigNotFound) {
		t.Fatalf("get after delete = %v, want ErrWorkbookEngineConfigNotFound", err)
	}
}

func TestWorkbookEngines_ManagedStoreMergeVaultResolutionAndEnvironmentPolicies(t *testing.T) {
	kr, err := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x77}, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	encryptSecret := func(ref, dsn string) model.QueryCredentialSecretRecord {
		t.Helper()
		ct, keyID, err := kr.Encrypt(ref, dsn)
		if err != nil {
			t.Fatal(err)
		}
		return model.QueryCredentialSecretRecord{CredentialRef: ref, KeyID: keyID, DSNCiphertext: ct}
	}

	resolver := NewCompositeCredentialResolver(
		memoryManagedSecretReader{recs: map[string]model.QueryCredentialSecretRecord{
			"CH_PROD_RO":    encryptSecret("CH_PROD_RO", "clickhouses://ch_ro:ch-vault-pw@127.0.0.1:9440/analytics"),
			"REDIS_PROD_RO": encryptSecret("REDIS_PROD_RO", "rediss://redis_ro:redis-vault-pw@127.0.0.1:6379/0"),
			"MONGO_PROD_RO": encryptSecret("MONGO_PROD_RO", "mongodb://mongo_ro:mongo-vault-pw@127.0.0.1:27017/orders"),
		}},
		kr,
		NewEnvCredentialResolverWithLookup(func(string) string { return "" }),
	)
	execSvc := &QueryExecutionService{credentials: resolver}

	// Seed a file-based Redis target (201) alongside DB-managed targets (301/302/303) to verify merge.
	redisDir := t.TempDir()
	fileRedisBody, _ := json.Marshal(map[string]any{
		"targetId": 201, "environment": "Staging", "address": "127.0.0.1:6380",
		"user": "file_ro", "credentialRef": "REDIS_FILE_RO", "caPem": "file-ca",
		"users": []uint64{1}, "keys": map[string]string{"file:k": "raw_copy_allowed"},
	})
	if err := os.WriteFile(filepath.Join(redisDir, "file-target.json"), fileRedisBody, 0o600); err != nil {
		t.Fatal(err)
	}

	managedStore := &memoryWorkbookConfigStore{rows: map[uint64]model.WorkbookEngineConfig{
		301: {
			ResourceID: 301, ResourceName: "ch-prod", EnvironmentName: "Production", EnvironmentSlug: "prod",
			Engine: model.WorkbookEngineTypeClickHouse, CredentialRef: "CH_PROD_RO",
			EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments, Enabled: true,
			Config: json.RawMessage(`{"address":"127.0.0.1:9440","database":"analytics","user":"ch_ro","users":[1],"tables":{"events":{"uuid":"11111111-1111-4111-8111-111111111111","columns":["id"],"worksheet":true}}}`),
		},
		302: {
			ResourceID: 302, ResourceName: "redis-prod", EnvironmentName: "Production", EnvironmentSlug: "prod",
			Engine: model.WorkbookEngineTypeRedis, CredentialRef: "REDIS_PROD_RO",
			EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments, Enabled: true,
			Config: json.RawMessage(`{"address":"127.0.0.1:6379","user":"redis_ro","users":[1],"keys":{"order:1":"raw_copy_allowed"}}`),
		},
		303: {
			ResourceID: 303, ResourceName: "mongo-prod-blocked", EnvironmentName: "Production", EnvironmentSlug: "prod",
			Engine: model.WorkbookEngineTypeMongoDB, CredentialRef: "MONGO_PROD_RO",
			EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly, Enabled: true,
			Config: json.RawMessage(`{"address":"127.0.0.1:27017","database":"orders","user":"mongo_ro","users":[1],"collections":{"orders":{"_id":"raw_copy_allowed"}}}`),
		},
		304: {
			ResourceID: 304, ResourceName: "mongo-prod-disabled", EnvironmentName: "Production", EnvironmentSlug: "prod",
			Engine: model.WorkbookEngineTypeMongoDB, CredentialRef: "MONGO_PROD_RO",
			EnvironmentPolicy: model.QueryEnvPolicyDisabled, Enabled: true,
			Config: json.RawMessage(`{"address":"127.0.0.1:27017","database":"orders","user":"mongo_ro","users":[1],"collections":{"orders":{"_id":"raw_copy_allowed"}}}`),
		},
		305: {
			ResourceID: 305, ResourceName: "mongo-prod-all", EnvironmentName: "Production", EnvironmentSlug: "prod",
			Engine: model.WorkbookEngineTypeMongoDB, CredentialRef: "MONGO_PROD_RO",
			EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments, Enabled: true,
			Config: json.RawMessage(`{"address":"127.0.0.1:27017","database":"orders","user":"mongo_ro","users":[1],"collections":{"orders":{"_id":"raw_copy_allowed"}}}`),
		},
	}}

	chSvc := NewCHPreview("", execSvc, nil).WithManagedConfigStore(managedStore)
	defer chSvc.Close()
	redisSvc := NewRedisWorksheet(redisDir, execSvc).WithManagedConfigStore(managedStore)
	mongoSvc := NewMongoWorksheet("", execSvc, "snapshot-secret").WithManagedConfigStore(managedStore)

	// Diagnostics merge file + DB-managed cleanly.
	redisDiag := redisSvc.Diagnostics()
	if redisDiag.Mode != model.WorkbookEngineModeMulti || len(redisDiag.ConfiguredTargets) != 2 {
		t.Fatalf("redis merged diagnostics = %+v, want multi with 2 targets (201 file + 302 managed)", redisDiag)
	}
	chDiag := chSvc.Diagnostics()
	if chDiag.Mode != model.WorkbookEngineModeMulti || len(chDiag.ConfiguredTargets) != 1 || chDiag.ConfiguredTargets[0].TargetID != 301 {
		t.Fatalf("ch managed diagnostics = %+v", chDiag)
	}
	mongoDiag := mongoSvc.Diagnostics()
	if mongoDiag.Mode != model.WorkbookEngineModeMulti || len(mongoDiag.ConfiguredTargets) != 1 || mongoDiag.ConfiguredTargets[0].TargetID != 305 {
		t.Fatalf("mongo managed diagnostics should admit only 305 (303 non_prod_only on Prod & 304 disabled must fail closed): %+v", mongoDiag)
	}

	// Production ClickHouse with all_environments becomes ready via Vault secret without legacy query_target_credentials.
	chTarget := model.QueryTarget{
		ResourceID:        301,
		EnvironmentSlug:   "prod",
		ConnectionContext: model.QueryTargetConnectionContext{Engine: "clickhouse", Environment: "Production", Host: "127.0.0.1", Port: 9440},
	}
	chSvc.ApplyWorksheetActions(context.Background(), &chTarget, 1)
	if !chTarget.AvailableActions.Run || chTarget.Readiness != model.ReadinessReady || chTarget.ClickHouseGeneration == "" {
		t.Fatalf("managed Production ClickHouse target not ready: %+v", chTarget)
	}
	// Personal query token MUST STILL be blocked from Production target!
	if eligiblePersonalTarget(chTarget, true) {
		t.Fatal("personal token eligibility must remain blocked for Production targets even under all_environments")
	}

	// Production Redis with all_environments becomes ready via Vault secret.
	redisTarget := model.QueryTarget{
		ResourceID:        302,
		EnvironmentSlug:   "prod",
		ConnectionContext: model.QueryTargetConnectionContext{Engine: "redis", Environment: "Production", Host: "127.0.0.1", Port: 6379},
	}
	redisSvc.ApplyWorksheetActions(context.Background(), &redisTarget, 1)
	if !redisTarget.AvailableActions.Run || redisTarget.Readiness != model.ReadinessReady {
		t.Fatalf("managed Production Redis target not ready: %+v", redisTarget)
	}

	// Production MongoDB with non_prod_only (303) and disabled (304) fail closed; all_environments (305) is ready.
	for _, blockedID := range []uint64{303, 304} {
		mt := model.QueryTarget{
			ResourceID:        blockedID,
			EnvironmentSlug:   "prod",
			ConnectionContext: model.QueryTargetConnectionContext{Engine: "mongodb", Environment: "Production", Host: "127.0.0.1", Port: 27017},
		}
		mongoSvc.ApplyWorksheetActions(context.Background(), &mt, 1)
		if mt.AvailableActions.Run || mt.Readiness == model.ReadinessReady {
			t.Fatalf("mongo target %d must fail closed under policy, got %+v", blockedID, mt)
		}
	}
	mongoOK := model.QueryTarget{
		ResourceID:        305,
		EnvironmentSlug:   "prod",
		ConnectionContext: model.QueryTargetConnectionContext{Engine: "mongodb", Environment: "Production", Host: "127.0.0.1", Port: 27017},
	}
	mongoSvc.ApplyWorksheetActions(context.Background(), &mongoOK, 1)
	if !mongoOK.AvailableActions.Run || mongoOK.Readiness != model.ReadinessReady {
		t.Fatalf("managed Production MongoDB target 305 not ready: %+v", mongoOK)
	}
}

func mintWorkbookTestCertPEM(t *testing.T) []byte {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestWorkbookEngines_P0RevocationFailClosedVersioningTargetBindingAndPersonalToken(t *testing.T) {
	ctx := context.Background()
	caPEM := mintWorkbookTestCertPEM(t)

	// 1. Set up valid file-based approvals on disk for ClickHouse (401), Redis (402), and MongoDB (403).
	chDir := t.TempDir()
	if err := os.Chmod(chDir, 0o700); err != nil {
		t.Fatal(err)
	}
	chFileJSON := `{
		"targetId":401,"environment":"Staging","address":"127.0.0.1:9440","database":"analytics",
		"credentialRef":"CH_FILE_RO","user":"ch_ro","users":[1],
		"tables":{"events":{"uuid":"11111111-1111-4111-8111-111111111111","columns":["id"],"worksheet":true}}
	}`
	if err := os.WriteFile(filepath.Join(chDir, "active.json"), []byte(chFileJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chDir, "ca.pem"), caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chDir, "lease"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}

	redisDir := t.TempDir()
	redisFileJSON := `{
		"targetId":402,"environment":"Staging","address":"127.0.0.1:6379","user":"redis_ro",
		"credentialRef":"REDIS_FILE_RO","caPem":"` + string(bytes.ReplaceAll(caPEM, []byte("\n"), []byte(`\n`))) + `",
		"users":[1],"keys":{"order:1":"raw_copy_allowed"}
	}`
	if err := os.WriteFile(filepath.Join(redisDir, "r402.json"), []byte(redisFileJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	mongoDir := t.TempDir()
	mongoFileJSON := `{
		"targetId":403,"environment":"Staging","address":"127.0.0.1:27017","database":"orders","user":"mongo_ro",
		"credentialRef":"MONGO_FILE_RO","caPem":"` + string(bytes.ReplaceAll(caPEM, []byte("\n"), []byte(`\n`))) + `",
		"users":[1],"collections":{"orders":{"_id":"raw_copy_allowed"}}
	}`
	if err := os.WriteFile(filepath.Join(mongoDir, "m403.json"), []byte(mongoFileJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	kr, err := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x55}, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	seal := func(ref, dsn string) model.QueryCredentialSecretRecord {
		ct, kid, err := kr.Encrypt(ref, dsn)
		if err != nil {
			t.Fatal(err)
		}
		return model.QueryCredentialSecretRecord{CredentialRef: ref, KeyID: kid, DSNCiphertext: ct}
	}
	resolver := NewCompositeCredentialResolver(
		memoryManagedSecretReader{recs: map[string]model.QueryCredentialSecretRecord{
			"CH_MGD_RO":    seal("CH_MGD_RO", "clickhouses://ch_ro:pw@127.0.0.1:9440/analytics"),
			"REDIS_MGD_RO": seal("REDIS_MGD_RO", "rediss://redis_ro:pw@127.0.0.1:6379/0"),
			"MONGO_MGD_RO": seal("MONGO_MGD_RO", "mongodb://mongo_ro:pw@127.0.0.1:27017/orders"),
		}},
		kr,
		NewEnvCredentialResolverWithLookup(func(string) string { return "" }),
	)
	execSvc := &QueryExecutionService{credentials: resolver}

	store := &memoryWorkbookConfigStore{rows: map[uint64]model.WorkbookEngineConfig{}}
	chSvc := NewCHPreview(chDir, execSvc, nil).WithManagedConfigStore(store)
	defer chSvc.Close()
	redisSvc := NewRedisWorksheet(redisDir, execSvc).WithManagedConfigStore(store)
	mongoSvc := NewMongoWorksheet(mongoDir, execSvc, "snapshot-hmac-secret-key").WithManagedConfigStore(store)

	chTarget401 := model.QueryTarget{ResourceID: 401, EnvironmentSlug: "staging", ConnectionContext: model.QueryTargetConnectionContext{Engine: "clickhouse", Environment: "Staging", Host: "127.0.0.1", Port: 9440}}
	redisTarget402 := model.QueryTarget{ResourceID: 402, EnvironmentSlug: "staging", ConnectionContext: model.QueryTargetConnectionContext{Engine: "redis", Environment: "Staging", Host: "127.0.0.1", Port: 6379}}
	mongoTarget403 := model.QueryTarget{ResourceID: 403, EnvironmentSlug: "staging", ConnectionContext: model.QueryTargetConnectionContext{Engine: "mongodb", Environment: "Staging", Host: "127.0.0.1", Port: 27017}}

	// Baseline: with empty DB table, file approvals resolve cleanly across all 3 engines.
	lease, err := chSvc.acquireTargetContext(ctx, 401)
	if err != nil {
		t.Fatalf("baseline CH file approval failed: %v", err)
	}
	lease.Close()
	if _, err := redisSvc.approvalContext(ctx, redisTarget402, 1); err != nil {
		t.Fatalf("baseline Redis file approval failed: %v", err)
	}
	if _, err := mongoSvc.approvalContext(ctx, mongoTarget403, 1); err != nil {
		t.Fatalf("baseline Mongo file approval failed: %v", err)
	}

	// P0 #1a: Disabled (or policy='disabled' or archived) DB row MUST override and deny file approval!
	chCfgJSON := json.RawMessage(`{"address":"127.0.0.1:9440","database":"analytics","user":"ch_ro","users":[1],"tables":{"events":{"uuid":"11111111-1111-4111-8111-111111111111","columns":["id"],"worksheet":true}}}`)
	redisCfgJSON := json.RawMessage(`{"address":"127.0.0.1:6379","user":"redis_ro","users":[1],"keys":{"order:1":"raw_copy_allowed"}}`)
	mongoCfgJSON := json.RawMessage(`{"address":"127.0.0.1:27017","database":"orders","user":"mongo_ro","users":[1],"collections":{"orders":{"_id":"raw_copy_allowed"}}}`)

	for _, tc := range []struct {
		name     string
		enabled  bool
		policy   model.QueryEnvironmentPolicy
		archived bool
	}{
		{"enabled=false overrides file approval", false, model.QueryEnvPolicyAllEnvironments, false},
		{"environment_policy=disabled overrides file approval", true, model.QueryEnvPolicyDisabled, false},
		{"archived resource overrides file approval", true, model.QueryEnvPolicyAllEnvironments, true},
	} {
		t.Run("P0_revocation_"+tc.name, func(t *testing.T) {
			store.listErr = nil
			store.rows = map[uint64]model.WorkbookEngineConfig{
				401: {ResourceID: 401, EnvironmentName: "Staging", ResourceArchived: tc.archived, Engine: model.WorkbookEngineTypeClickHouse, CredentialRef: "CH_MGD_RO", EnvironmentPolicy: tc.policy, Enabled: tc.enabled, Version: 1, Config: chCfgJSON},
				402: {ResourceID: 402, EnvironmentName: "Staging", ResourceArchived: tc.archived, Engine: model.WorkbookEngineTypeRedis, CredentialRef: "REDIS_MGD_RO", EnvironmentPolicy: tc.policy, Enabled: tc.enabled, Version: 1, Config: redisCfgJSON},
				403: {ResourceID: 403, EnvironmentName: "Staging", ResourceArchived: tc.archived, Engine: model.WorkbookEngineTypeMongoDB, CredentialRef: "MONGO_MGD_RO", EnvironmentPolicy: tc.policy, Enabled: tc.enabled, Version: 1, Config: mongoCfgJSON},
			}
			if l, err := chSvc.acquireTargetContext(ctx, 401); !errors.Is(err, ErrQueryNotAllowed) {
				if l != nil {
					l.Close()
				}
				t.Fatalf("ClickHouse must deny revoked managed target 401 instead of falling back to file, got err=%v", err)
			}
			if len(chSvc.DiagnosticsContext(ctx).ConfiguredTargets) != 0 {
				t.Fatalf("ClickHouse diagnostics must not expose revoked target 401: %+v", chSvc.DiagnosticsContext(ctx))
			}
			if _, err := redisSvc.approvalContext(ctx, redisTarget402, 1); !errors.Is(err, ErrQueryNotAllowed) {
				t.Fatalf("Redis must deny revoked managed target 402 instead of falling back to file, got err=%v", err)
			}
			if len(redisSvc.DiagnosticsContext(ctx).ConfiguredTargets) != 0 {
				t.Fatalf("Redis diagnostics must not expose revoked target 402: %+v", redisSvc.DiagnosticsContext(ctx))
			}
			if _, err := mongoSvc.approvalContext(ctx, mongoTarget403, 1); !errors.Is(err, ErrQueryNotAllowed) {
				t.Fatalf("MongoDB must deny revoked managed target 403 instead of falling back to file, got err=%v", err)
			}
			if len(mongoSvc.DiagnosticsContext(ctx).ConfiguredTargets) != 0 {
				t.Fatalf("MongoDB diagnostics must not expose revoked target 403: %+v", mongoSvc.DiagnosticsContext(ctx))
			}
		})
	}

	// P0 #1b: DB lookup error MUST fail closed (deny execution and discovery, NEVER fall back to file approval!).
	t.Run("P0_db_lookup_error_fails_closed_all_engines", func(t *testing.T) {
		store.rows = map[uint64]model.WorkbookEngineConfig{}
		store.listErr = errors.New("mysql read timeout")
		defer func() { store.listErr = nil }()

		if l, err := chSvc.acquireTargetContext(ctx, 401); !errors.Is(err, ErrQueryNotAllowed) {
			if l != nil {
				l.Close()
			}
			t.Fatalf("ClickHouse must fail closed on DB error, got err=%v", err)
		}
		if len(chSvc.DiagnosticsContext(ctx).ConfiguredTargets) != 0 {
			t.Fatalf("ClickHouse diagnostics must fail closed on DB error: %+v", chSvc.DiagnosticsContext(ctx))
		}
		if _, err := redisSvc.approvalContext(ctx, redisTarget402, 1); !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("Redis must fail closed on DB error, got err=%v", err)
		}
		if len(redisSvc.DiagnosticsContext(ctx).ConfiguredTargets) != 0 {
			t.Fatalf("Redis diagnostics must fail closed on DB error: %+v", redisSvc.DiagnosticsContext(ctx))
		}
		if _, err := mongoSvc.approvalContext(ctx, mongoTarget403, 1); !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("MongoDB must fail closed on DB error, got err=%v", err)
		}
		if len(mongoSvc.DiagnosticsContext(ctx).ConfiguredTargets) != 0 {
			t.Fatalf("MongoDB diagnostics must fail closed on DB error: %+v", mongoSvc.DiagnosticsContext(ctx))
		}
	})

	// P0 #2: Monotonic version bump invalidates ClickHouseGeneration and MongoSnapshot even when config_json is unchanged!
	t.Run("P0_monotonic_version_invalidates_ch_generation_and_mongo_snapshot", func(t *testing.T) {
		store.listErr = nil
		store.rows = map[uint64]model.WorkbookEngineConfig{
			401: {ResourceID: 401, EnvironmentName: "Staging", Engine: model.WorkbookEngineTypeClickHouse, CredentialRef: "CH_MGD_RO", EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments, Enabled: true, Version: 1, Config: chCfgJSON},
			403: {ResourceID: 403, EnvironmentName: "Staging", Engine: model.WorkbookEngineTypeMongoDB, CredentialRef: "MONGO_MGD_RO", EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments, Enabled: true, Version: 1, Config: mongoCfgJSON},
		}

		t1 := chTarget401
		chSvc.ApplyWorksheetActions(ctx, &t1, 1)
		genV1 := t1.ClickHouseGeneration
		if genV1 == "" {
			t.Fatal("expected non-empty ClickHouseGeneration for version 1")
		}
		rec401 := store.rows[401]
		rec401.Version = 2
		store.rows[401] = rec401
		t2 := chTarget401
		chSvc.ApplyWorksheetActions(ctx, &t2, 1)
		if t2.ClickHouseGeneration == "" || t2.ClickHouseGeneration == genV1 {
			t.Fatalf("ClickHouseGeneration must change on version bump (v1=%q v2=%q)", genV1, t2.ClickHouseGeneration)
		}

		// MongoDB snapshot signed under version 1 MUST be rejected once version bumps to 2.
		aV1, err := mongoSvc.approvalContext(ctx, mongoTarget403, 1)
		if err != nil {
			t.Fatalf("mongo approval v1: %v", err)
		}
		id := model.QueryExecutionIdentity{Kind: model.QueryExecutionActorUser, ID: 1}
		q := mongoFindQuery{collection: "orders", sort: bson.D{{Key: "_id", Value: int32(1)}}}
		reqPage1 := model.QueryExecuteRequest{
			Statement:  `db.orders.find({}).sort({"_id":1})`,
			Pagination: &model.QueryExecutePaginationRequest{Page: 1, PageSize: 10},
		}
		p1, err := mongoSvc.preparePage(id, mongoTarget403, reqPage1, aV1, q, 100)
		if err != nil {
			t.Fatalf("preparePage v1: %v", err)
		}
		snapToken := mongoSvc.signSnapshot(mongoSnapshot{Timestamp: bson.Timestamp{T: 1700000000, I: 1}, Expires: time.Now().Add(time.Minute).Unix()}, p1.Binding)

		// Same version accepts page 2.
		reqPage2 := model.QueryExecuteRequest{
			Statement:     reqPage1.Statement,
			Pagination:    &model.QueryExecutePaginationRequest{Page: 2, PageSize: 10},
			MongoSnapshot: snapToken,
		}
		if _, err := mongoSvc.preparePage(id, mongoTarget403, reqPage2, aV1, q, 100); err != nil {
			t.Fatalf("preparePage v1 page 2 should succeed: %v", err)
		}

		// Bump managed version 1 -> 2 with identical config_json -> snapshot token MUST fail validation!
		rec403 := store.rows[403]
		rec403.Version = 2
		store.rows[403] = rec403
		aV2, err := mongoSvc.approvalContext(ctx, mongoTarget403, 1)
		if err != nil {
			t.Fatalf("mongo approval v2: %v", err)
		}
		if _, err := mongoSvc.preparePage(id, mongoTarget403, reqPage2, aV2, q, 100); !errors.Is(err, ErrQueryValidationFailed) {
			t.Fatalf("MongoSnapshot from version 1 must be invalidated after version bump to 2, got err=%v", err)
		}
	})

	// P1 #3a: Target-binding SSRF checks (address == host:port and environment == target.Environment) on managed path.
	t.Run("P1_managed_target_binding_blocks_address_and_environment_mismatch", func(t *testing.T) {
		store.listErr = nil
		store.rows = map[uint64]model.WorkbookEngineConfig{
			401: {ResourceID: 401, EnvironmentName: "Production", Engine: model.WorkbookEngineTypeClickHouse, CredentialRef: "CH_MGD_RO", EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments, Enabled: true, Version: 1, Config: chCfgJSON},
			402: {ResourceID: 402, EnvironmentName: "Production", Engine: model.WorkbookEngineTypeRedis, CredentialRef: "REDIS_MGD_RO", EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments, Enabled: true, Version: 1, Config: redisCfgJSON},
			403: {ResourceID: 403, EnvironmentName: "Production", Engine: model.WorkbookEngineTypeMongoDB, CredentialRef: "MONGO_MGD_RO", EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments, Enabled: true, Version: 1, Config: mongoCfgJSON},
		}

		// ClickHouse: wrong port & wrong environment must fail closed.
		chBadAddr := model.QueryTarget{ResourceID: 401, EnvironmentSlug: "prod", ConnectionContext: model.QueryTargetConnectionContext{Engine: "clickhouse", Environment: "Production", Host: "127.0.0.1", Port: 9999}}
		chSvc.ApplyWorksheetActions(ctx, &chBadAddr, 1)
		if chBadAddr.AvailableActions.Run {
			t.Fatal("ClickHouse managed path must reject address mismatch")
		}
		chBadEnv := model.QueryTarget{ResourceID: 401, EnvironmentSlug: "staging", ConnectionContext: model.QueryTargetConnectionContext{Engine: "clickhouse", Environment: "Staging", Host: "127.0.0.1", Port: 9440}}
		chSvc.ApplyWorksheetActions(ctx, &chBadEnv, 1)
		if chBadEnv.AvailableActions.Run {
			t.Fatal("ClickHouse managed path must reject environment mismatch")
		}

		// Redis: wrong host & wrong environment must fail closed.
		redisBadAddr := model.QueryTarget{ResourceID: 402, EnvironmentSlug: "prod", ConnectionContext: model.QueryTargetConnectionContext{Engine: "redis", Environment: "Production", Host: "10.0.0.99", Port: 6379}}
		if _, err := redisSvc.approvalContext(ctx, redisBadAddr, 1); !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("Redis managed path must reject address mismatch, got %v", err)
		}
		redisBadEnv := model.QueryTarget{ResourceID: 402, EnvironmentSlug: "staging", ConnectionContext: model.QueryTargetConnectionContext{Engine: "redis", Environment: "Staging", Host: "127.0.0.1", Port: 6379}}
		if _, err := redisSvc.approvalContext(ctx, redisBadEnv, 1); !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("Redis managed path must reject environment mismatch, got %v", err)
		}

		// MongoDB: wrong port & wrong environment must fail closed.
		mongoBadAddr := model.QueryTarget{ResourceID: 403, EnvironmentSlug: "prod", ConnectionContext: model.QueryTargetConnectionContext{Engine: "mongodb", Environment: "Production", Host: "127.0.0.1", Port: 27099}}
		if _, err := mongoSvc.approvalContext(ctx, mongoBadAddr, 1); !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("MongoDB managed path must reject address mismatch, got %v", err)
		}
		mongoBadEnv := model.QueryTarget{ResourceID: 403, EnvironmentSlug: "staging", ConnectionContext: model.QueryTargetConnectionContext{Engine: "mongodb", Environment: "Staging", Host: "127.0.0.1", Port: 27017}}
		if _, err := mongoSvc.approvalContext(ctx, mongoBadEnv, 1); !errors.Is(err, ErrQueryNotAllowed) {
			t.Fatalf("MongoDB managed path must reject environment mismatch, got %v", err)
		}
	})

	// P1 #3b: Personal query tokens remain strictly blocked from ALL Production targets (all engines).
	t.Run("P1_personal_tokens_strictly_blocked_from_production_targets", func(t *testing.T) {
		for _, engine := range []string{"mysql", "postgresql", "clickhouse", "redis", "mongodb"} {
			prodTarget := model.QueryTarget{
				ResourceID:        900,
				EnvironmentSlug:   "prod",
				ConnectionContext: model.QueryTargetConnectionContext{Engine: engine, Environment: "Production", Host: "127.0.0.1", Port: 1234},
			}
			if eligiblePersonalTarget(prodTarget, true) {
				t.Fatalf("eligiblePersonalTarget(%s Production) = true, want false", engine)
			}
		}
	})
}
