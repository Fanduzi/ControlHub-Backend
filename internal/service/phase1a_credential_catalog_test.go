package service

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type batchCredentialMetadataStore struct {
	rows        map[uint64][]model.QueryCredentialMetadata
	invalid     map[uint64]bool
	batchCalls  int
	singleCalls int
}

func (b *batchCredentialMetadataStore) GetCredential(_ context.Context, _ uint64, _ string) (model.QueryCredentialMetadata, error) {
	b.singleCalls++
	return model.QueryCredentialMetadata{}, nil
}

func (b *batchCredentialMetadataStore) UpsertCredentialMetadataWithAudit(context.Context, model.QueryCredentialMetadata, uint64, string, string) error {
	return nil
}

func (b *batchCredentialMetadataStore) DeleteCredentialMetadataWithAudit(context.Context, uint64, string, uint64, string, string) error {
	return nil
}

func (b *batchCredentialMetadataStore) InsertAuditEvent(context.Context, uint64, uint64, string, string) error {
	return nil
}

func (b *batchCredentialMetadataStore) ListCredentialsByResourceIDs(_ context.Context, _ []uint64) (map[uint64][]model.QueryCredentialMetadata, map[uint64]bool, error) {
	b.batchCalls++
	return b.rows, b.invalid, nil
}

func TestQueryCredentialServiceGetStatusesBatchUsesTwoQueriesAndPreservesFailClosed(t *testing.T) {
	mysqlOK := mysqlTarget("Staging")
	mysqlOK.ResourceID = 10
	mysqlMissing := mysqlTarget("Staging")
	mysqlMissing.ResourceID = 11
	mysqlCorrupt := mysqlTarget("Staging")
	mysqlCorrupt.ResourceID = 12
	pgMulti := model.QueryTarget{
		ResourceID: 13, ResourceName: "pg-staging", DisplayName: "PG Staging",
		ResourceType: model.ResourceTypeDatabaseInstance,
		ConnectionContext: model.QueryTargetConnectionContext{
			Environment: "Staging", Engine: "postgresql", Host: "pg.internal", Port: 5432,
		},
	}

	var queries []model.QueryTargetListQuery
	targetRepo := fakeTargetRepo{
		targets: []model.QueryTarget{mysqlOK, mysqlMissing, mysqlCorrupt, pgMulti},
		queries: &queries,
	}
	store := &batchCredentialMetadataStore{
		rows: map[uint64][]model.QueryCredentialMetadata{
			10: {{ResourceID: 10, Engine: "mysql", CredentialRef: "OK_REF", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly}},
			12: {{ResourceID: 12, Engine: "mysql", CredentialRef: "mysql://leak:pw@host/db", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly}},
			13: {
				{ResourceID: 13, DatabaseName: "orders", DefaultSchema: "public", Engine: "postgresql", CredentialRef: "PG_ORDERS_RO", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly},
				{ResourceID: 13, DatabaseName: "billing", DefaultSchema: "public", Engine: "postgresql", CredentialRef: "PG_BILLING_RO", Enabled: false, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly},
			},
		},
		invalid: map[uint64]bool{12: true},
	}
	resolver := &mapCredentialResolver{
		dsns: map[string]string{
			"OK_REF":       testResolverDSN,
			"PG_ORDERS_RO": "postgres://ro:secret@pg.internal:5432/orders?sslmode=disable",
		},
	}
	svc := NewQueryCredentialService(targetRepo, store, resolver)

	resp, err := svc.GetStatusesBatch(context.Background(), []uint64{10, 11, 12, 13, 999, 10})
	if err != nil {
		t.Fatalf("GetStatusesBatch: %v", err)
	}
	if len(queries) != 1 || store.batchCalls != 1 || store.singleCalls != 0 {
		t.Fatalf("queries=%d batchCalls=%d singleCalls=%d, want 1/1/0", len(queries), store.batchCalls, store.singleCalls)
	}
	if len(resp.Items) != 5 {
		t.Fatalf("len(items) = %d, want 5 (10, 11, 12, 13@orders, 13@billing; unknown 999 omitted)", len(resp.Items))
	}
	if resp.Items[0].ResourceID != 10 || resp.Items[0].RuntimeStatus != model.QueryCredentialRuntimeSecretResolved || !resp.Items[0].ExecutionEligible {
		t.Fatalf("item[0] = %+v", resp.Items[0])
	}
	if resp.Items[1].ResourceID != 11 || resp.Items[1].RuntimeStatus != model.QueryCredentialRuntimeMissingMetadata || resp.Items[1].Configured {
		t.Fatalf("item[1] = %+v", resp.Items[1])
	}
	if resp.Items[2].ResourceID != 12 || resp.Items[2].RuntimeStatus != model.QueryCredentialRuntimeInvalidRef || resp.Items[2].CredentialRef != "" {
		t.Fatalf("corrupt item[2] must fail closed with empty ref, got %+v", resp.Items[2])
	}
	if resp.Items[3].ResourceID != 13 || resp.Items[3].Database != "orders" || resp.Items[3].RuntimeStatus != model.QueryCredentialRuntimeSecretResolved {
		t.Fatalf("pg item[3] = %+v", resp.Items[3])
	}
	if resp.Items[4].ResourceID != 13 || resp.Items[4].Database != "billing" || resp.Items[4].RuntimeStatus != model.QueryCredentialRuntimeDisabled {
		t.Fatalf("pg item[4] = %+v", resp.Items[4])
	}
}

type mapCredentialResolver struct {
	mu   sync.Mutex
	dsns map[string]string
}

func (m *mapCredentialResolver) Resolve(_ context.Context, ref string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if dsn, ok := m.dsns[ref]; ok {
		return dsn, nil
	}
	return "", fmt.Errorf("not found: %s", ref)
}

type delayedCatalogResolver struct {
	delay time.Duration
	dsn   string
}

func (d delayedCatalogResolver) Resolve(ctx context.Context, _ string) (string, error) {
	select {
	case <-time.After(d.delay):
		return d.dsn, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func TestSchemaCatalogSearchRunsConcurrentlyAndPreservesDeterministicOrder(t *testing.T) {
	const targetCount = 6
	targets := make([]model.QueryTarget, targetCount)
	creds := make(map[uint64]model.QueryCredentialMetadata, targetCount)
	clock := &fakeClock{t: time.Now()}
	cache := NewQuerySchemaCache(256, clock)
	term := "order_id"

	for i := range targetCount {
		id := uint64(i + 1)
		target := mysqlTarget("Staging")
		target.ResourceID = id
		target.ResourceName = fmt.Sprintf("mysql-%02d", id)
		target.DisplayName = fmt.Sprintf("MySQL %02d", id)
		target.EnvironmentSlug = "staging"
		targets[i] = target

		cred := enabledCred(model.QueryEnvPolicyNonProdOnly)
		cred.ResourceID = id
		cred.CredentialRef = fmt.Sprintf("MYSQL_%02d_RO", id)
		creds[id] = cred

		key := cacheKey("catalog-search", id, cred.CredentialRef, "", "", "", term, 1, catalogRowLimit+1, false)
		cache.Set(key, []model.SchemaCatalogMatch{{Database: "orders", Object: fmt.Sprintf("tbl_%02d", id), Kind: "table", Column: term}})
	}

	repo := fakeTargetRepo{targets: targets}
	audit := &fakeExecRepo{credentials: creds}
	resolver := delayedCatalogResolver{delay: 60 * time.Millisecond, dsn: testResolverDSN}
	svc := NewQuerySchemaService(NewTargetAccessResolver(repo, audit, resolver), nil, cache, audit, clock)

	start := time.Now()
	result, err := svc.SearchCatalog(context.Background(), 44, NewQueryTargetService(repo), 0, term)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("SearchCatalog: %v", err)
	}
	// Serial would take >= 360ms; 6 concurrent workers should finish in ~60-180ms.
	if elapsed >= 280*time.Millisecond {
		t.Fatalf("SearchCatalog took %v, expected concurrent execution across %d targets", elapsed, targetCount)
	}
	if len(result.Items) != targetCount || result.TargetsChecked != targetCount {
		t.Fatalf("items=%d checked=%d, want %d", len(result.Items), result.TargetsChecked, targetCount)
	}
	for i, item := range result.Items {
		wantID := uint64(i + 1)
		if item.TargetID != wantID {
			t.Fatalf("item[%d].TargetID = %d, want deterministic order %d", i, item.TargetID, wantID)
		}
	}
	if len(audit.auditEvents) != targetCount {
		t.Fatalf("auditEvents = %d, want %d", len(audit.auditEvents), targetCount)
	}
}
