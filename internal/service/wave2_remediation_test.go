package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type dynamicRefResourceRepo struct {
	fakeResourceWriteRepo
	envs   map[uint64]bool
	owners map[uint64]bool
}

func (r *dynamicRefResourceRepo) EnvironmentExists(_ context.Context, id uint64) (bool, error) {
	return r.envs[id], nil
}

func (r *dynamicRefResourceRepo) OwnerExists(_ context.Context, id uint64) (bool, error) {
	return r.owners[id], nil
}

func TestResourceService_CreateRejectsInvalidAliasesAndExternalIdentifiers(t *testing.T) {
	t.Parallel()

	svc := newResourceServiceForTest(&fakeResourceWriteRepo{})
	base := model.ResourceCreateInput{
		ResourceType:    model.ResourceTypeService,
		ResourceSubtype: "api",
		Name:            "orders-api",
		DisplayName:     "Orders API",
		EnvironmentID:   1,
		OwnerID:         1,
		LifecycleStatus: model.LifecycleStatusRunning,
		HealthStatus:    model.HealthStatusHealthy,
		Origin:          model.ResourceOriginManual,
		Labels:          map[string]string{},
		Profile:         map[string]any{"systemName": "orders"},
	}

	t.Run("invalid alias fails validation instead of silent strip", func(t *testing.T) {
		in := base
		in.Aliases = []string{"valid-alias", "INVALID ALIAS!"}
		_, err := svc.Create(context.Background(), in)
		var ve *ValidationError
		if !errors.As(err, &ve) || ve.Fields["aliases"] == "" {
			t.Fatalf("Create invalid aliases err = %v, want ValidationError on aliases", err)
		}
	})

	t.Run("invalid external identifier fails validation instead of silent strip", func(t *testing.T) {
		in := base
		in.ExternalIdentifiers = []model.ResourceExternalIdentifier{{System: "BAD SYSTEM!", Value: "123"}}
		_, err := svc.Create(context.Background(), in)
		var ve *ValidationError
		if !errors.As(err, &ve) || ve.Fields["externalIdentifiers"] == "" {
			t.Fatalf("Create invalid externalIdentifiers err = %v, want ValidationError on externalIdentifiers", err)
		}
	})
}

func TestResourceService_CreateUsesRepositoryReferenceExistence(t *testing.T) {
	t.Parallel()

	repo := &dynamicRefResourceRepo{
		envs:   map[uint64]bool{42: true},
		owners: map[uint64]bool{99: true},
	}
	svc := NewResourceService(repo, emptyCompletenessRelationReader{})
	created, err := svc.Create(context.Background(), model.ResourceCreateInput{
		ResourceType:    model.ResourceTypeService,
		ResourceSubtype: "api",
		Name:            "dynamic-ref-svc",
		DisplayName:     "Dynamic Ref Service",
		EnvironmentID:   42,
		OwnerID:         99,
		LifecycleStatus: model.LifecycleStatusRunning,
		HealthStatus:    model.HealthStatusHealthy,
		Origin:          model.ResourceOriginManual,
		Labels:          map[string]string{},
		Profile:         map[string]any{"systemName": "billing"},
	})
	if err != nil {
		t.Fatalf("Create with dynamic env/owner IDs failed: %v", err)
	}
	if created.EnvironmentID != 42 || created.OwnerID != 99 {
		t.Fatalf("created env/owner = %d/%d, want 42/99", created.EnvironmentID, created.OwnerID)
	}
}

func TestQuerySchemaCache_DoContextIsolatesCallerCancel(t *testing.T) {
	t.Parallel()

	cache := NewQuerySchemaCache(16, &fakeClock{t: time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)})
	key := cacheKey("databases", 1, "CRED", "", "", "", "", 1, 20, false)

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	ctx1, cancel1 := context.WithCancel(context.Background())
	errCh1 := make(chan error, 1)
	go func() {
		_, err, _ := cache.DoContext(ctx1, key, func(sfCtx context.Context) (any, error) {
			calls.Add(1)
			close(started)
			select {
			case <-sfCtx.Done():
				return nil, sfCtx.Err()
			case <-release:
				return "ok-result", nil
			}
		})
		errCh1 <- err
	}()

	<-started

	caller2Entering := make(chan struct{})
	valCh2 := make(chan any, 1)
	errCh2 := make(chan error, 1)
	go func() {
		close(caller2Entering)
		val, err, _ := cache.DoContext(context.Background(), key, func(sfCtx context.Context) (any, error) {
			calls.Add(1)
			return "unexpected-second-call", nil
		})
		valCh2 <- val
		errCh2 <- err
	}()

	<-caller2Entering
	time.Sleep(20 * time.Millisecond)

	// Cancel caller 1 while caller 2 is waiting on the coalesced flight.
	cancel1()
	if err := <-errCh1; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller 1 error = %v, want context.Canceled", err)
	}

	close(release)
	if err := <-errCh2; err != nil {
		t.Fatalf("caller 2 failed after caller 1 cancel: %v", err)
	}
	if got := <-valCh2; got != "ok-result" {
		t.Fatalf("caller 2 value = %v, want ok-result", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("shared fn calls = %d, want 1", calls.Load())
	}
}

func TestQuerySchemaCache_SchemaListResponseUsesNegativeTTL(t *testing.T) {
	t.Parallel()

	clk := &fakeClock{t: time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)}
	cache := NewQuerySchemaCache(16, clk)
	key := cacheKey("schemas", 1, "CRED", "appdb", "", "", "", 1, 20, false)
	cache.Set(key, model.SchemaListResponse{Items: []model.SchemaSummary{}})

	clk.t = clk.t.Add(schemaCacheNegativeTTL + time.Second)
	if _, ok := cache.Get(key); ok {
		t.Fatal("empty SchemaListResponse must expire after negative TTL")
	}
}

type batchTestCredentialStore struct {
	batchCalls  atomic.Int32
	singleCalls atomic.Int32
	rows        map[uint64][]model.QueryCredentialMetadata
}

func (b *batchTestCredentialStore) GetCredential(_ context.Context, _ uint64, _ string) (model.QueryCredentialMetadata, error) {
	b.singleCalls.Add(1)
	return model.QueryCredentialMetadata{}, errors.New("unexpected single GetCredential call")
}

func (b *batchTestCredentialStore) ListCredentialsByResourceIDs(_ context.Context, resourceIDs []uint64) (map[uint64][]model.QueryCredentialMetadata, map[uint64]bool, error) {
	b.batchCalls.Add(1)
	out := make(map[uint64][]model.QueryCredentialMetadata, len(resourceIDs))
	for _, id := range resourceIDs {
		out[id] = b.rows[id]
	}
	return out, map[uint64]bool{}, nil
}

func TestQueryTargetService_ListBatchesCredentials(t *testing.T) {
	t.Parallel()

	targets := []model.QueryTarget{
		{ResourceID: 10, ConnectionContext: model.QueryTargetConnectionContext{Engine: "mysql", Environment: "staging", Host: "127.0.0.1", Port: 3306}},
		{ResourceID: 11, ConnectionContext: model.QueryTargetConnectionContext{Engine: "mysql", Environment: "staging", Host: "127.0.0.1", Port: 3306}},
		{ResourceID: 12, ConnectionContext: model.QueryTargetConnectionContext{Engine: "mysql", Environment: "staging", Host: "127.0.0.1", Port: 3306}},
	}
	store := &batchTestCredentialStore{
		rows: map[uint64][]model.QueryCredentialMetadata{
			10: {{ResourceID: 10, Engine: "mysql", CredentialRef: "RO_10", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly}},
			11: {{ResourceID: 11, Engine: "mysql", CredentialRef: "RO_11", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly}},
		},
	}
	svc := NewQueryTargetService(&fakeTargetRepo{targets: targets}).WithCredentialReader(store)
	items, _, err := svc.List(context.Background(), model.QueryTargetListQuery{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("len(items) = %d, want 3", len(items))
	}
	if store.batchCalls.Load() != 1 || store.singleCalls.Load() != 0 {
		t.Fatalf("batchCalls=%d singleCalls=%d, want 1/0", store.batchCalls.Load(), store.singleCalls.Load())
	}
}

type batchTestDisclosureReader struct {
	batchCalls  atomic.Int32
	singleCalls atomic.Int32
	policies    map[DisclosurePolicyScope]model.ResultDisclosurePolicy
}

func (b *batchTestDisclosureReader) ListByTarget(_ context.Context, _ uint64) ([]model.ResultDisclosurePolicy, error) {
	return nil, nil
}

func (b *batchTestDisclosureReader) GetByScope(_ context.Context, _ uint64, _, _, _, _ string) (model.ResultDisclosurePolicy, error) {
	b.singleCalls.Add(1)
	return model.ResultDisclosurePolicy{}, errors.New("unexpected single GetByScope call")
}

func (b *batchTestDisclosureReader) GetByScopes(_ context.Context, _ uint64, scopes []DisclosurePolicyScope) (map[DisclosurePolicyScope]model.ResultDisclosurePolicy, error) {
	b.batchCalls.Add(1)
	out := make(map[DisclosurePolicyScope]model.ResultDisclosurePolicy, len(scopes))
	for _, sc := range scopes {
		if p, ok := b.policies[sc]; ok {
			out[sc] = p
		}
	}
	return out, nil
}

func TestQueryDisclosureService_PreflightBatchesPolicyScopes(t *testing.T) {
	t.Parallel()

	inspector := &fakeSchemaInspector{
		detail: &ObjectDetail{
			Name:    "orders",
			Columns: []ColumnSummary{{Name: "id"}, {Name: "status"}, {Name: "email"}},
		},
	}
	reader := &batchTestDisclosureReader{
		policies: map[DisclosurePolicyScope]model.ResultDisclosurePolicy{
			{Database: "testdb", Object: "orders", Column: "id"}:     {Mode: model.ResultDisclosureRawCopyAllowed},
			{Database: "testdb", Object: "orders", Column: "status"}: {Mode: model.ResultDisclosureRawCopyAllowed},
			{Database: "testdb", Object: "orders", Column: "email"}:  {Mode: model.ResultDisclosureMaskedNoCopy},
		},
	}
	svc := NewQueryDisclosureService(reader, nil, inspector, &fakeTargetRepo{targets: []model.QueryTarget{{ResourceID: 1}}})
	plan, err := svc.Preflight(context.Background(), testDSN, 1, GuardedQuery{
		OriginalStatement: "SELECT id, email FROM orders WHERE status = 'open' ORDER BY id",
	})
	if err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if len(plan.Columns) != 2 {
		t.Fatalf("plan columns = %d, want 2", len(plan.Columns))
	}
	if reader.batchCalls.Load() != 1 || reader.singleCalls.Load() != 0 {
		t.Fatalf("batchCalls=%d singleCalls=%d, want 1/0", reader.batchCalls.Load(), reader.singleCalls.Load())
	}
}
