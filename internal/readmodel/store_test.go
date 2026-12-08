package readmodel

import (
	"context"
	"crypto/sha256"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func TestStore_StaticGettersReturnDefensiveCopiesAndLiveOwnerState(t *testing.T) {
	t.Parallel()

	ownerID := uint64(42)
	ownerVer := uint64(3)
	hash := sha256.Sum256([]byte("secret-material"))

	snap := &Snapshot{
		Epoch:    5,
		LoadedAt: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		UsersByID: map[uint64]model.UserCredential{
			42: {ID: 42, Email: "alice@example.com", RoleName: "admin", IsActive: true, AuthorizationVersion: 3},
		},
		MachineCredsByLookupID: map[string]MachineCredentialRecord{
			"lookup-1": {
				Principal: model.MachinePrincipal{
					ID:                        10,
					Name:                      "alice-mcp",
					OwnerUserID:               &ownerID,
					OwnerAuthorizationVersion: &ownerVer,
				},
				Credential: model.MachineCredential{
					ID:       99,
					LookupID: "lookup-1",
					Scopes:   []model.MachineScope{model.MachineScopeGovernedSelect},
				},
				SecretHash: hash,
			},
		},
		Environments: []model.Environment{{ID: 1, Name: "Staging", Slug: "staging"}},
		Owners:       []model.Owner{{ID: 2, Name: "Platform"}},
		Roles:        []model.Role{{ID: 3, Name: "admin"}},
		DisclosureByTarget: map[uint64][]model.ResultDisclosurePolicy{
			7: {{ID: 1, TargetResourceID: 7, DatabaseName: "appdb", SchemaName: "public", ObjectName: "orders", ColumnName: "id", Mode: model.ResultDisclosureRawCopyAllowed}},
		},
		DisclosureByScope: map[DisclosureScopeKey]model.ResultDisclosurePolicy{
			{TargetResourceID: 7, DatabaseName: "appdb", SchemaName: "public", ObjectName: "orders", ColumnName: "id"}: {
				ID: 1, TargetResourceID: 7, DatabaseName: "appdb", SchemaName: "public", ObjectName: "orders", ColumnName: "id", Mode: model.ResultDisclosureRawCopyAllowed,
			},
		},
		CredentialsByResource: map[uint64][]model.QueryCredentialMetadata{
			7: {{ID: 1, ResourceID: 7, Engine: "mysql", CredentialRef: "CONTROLHUB_Q_1", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly}},
		},
		InvalidCredentialResources: map[uint64]bool{8: true},
		SearchDocs: []ResourceSearchDoc{
			{ID: 101, TermsLower: []string{"orders-primary", "prod orders db", "10.0.1.5"}},
			{ID: 102, TermsLower: []string{"billing-api", "billing.internal.example"}},
		},
	}

	store := NewStaticStore(snap)
	defer store.Close()

	ctx := context.Background()

	// User getter returns defensive copy.
	u, ok, err := store.GetUserByID(ctx, 42)
	if err != nil || !ok || u.RoleName != "admin" || !u.IsActive || u.AuthorizationVersion != 3 {
		t.Fatalf("GetUserByID = (%+v, %v, %v)", u, ok, err)
	}
	u.RoleName = "viewer"
	u2, ok, _ := store.GetUserByID(ctx, 42)
	if !ok || u2.RoleName != "admin" {
		t.Fatalf("caller mutation leaked into snapshot: %+v", u2)
	}

	// Machine credential resolves live owner active + authorization_version.
	rec, ownerActive, ownerCurVer, ok, err := store.GetMachineCredential(ctx, "lookup-1")
	if err != nil || !ok || !ownerActive || ownerCurVer != 3 || rec.Credential.ID != 99 {
		t.Fatalf("GetMachineCredential = (%+v, active=%v, ver=%d, ok=%v, err=%v)", rec, ownerActive, ownerCurVer, ok, err)
	}
	rec.Credential.Scopes[0] = model.MachineScopeInventoryRead
	rec2, _, _, _, _ := store.GetMachineCredential(ctx, "lookup-1")
	if rec2.Credential.Scopes[0] != model.MachineScopeGovernedSelect {
		t.Fatalf("caller scope mutation leaked into snapshot: %+v", rec2.Credential.Scopes)
	}

	// Dictionaries return defensive copies.
	envs, err := store.ListEnvironments(ctx)
	if err != nil || len(envs) != 1 || envs[0].Slug != "staging" {
		t.Fatalf("ListEnvironments = (%+v, %v)", envs, err)
	}
	envs[0].Slug = "mutated"
	envs2, _ := store.ListEnvironments(ctx)
	if envs2[0].Slug != "staging" {
		t.Fatalf("caller env mutation leaked: %+v", envs2)
	}

	// Five-part canonical disclosure lookup (exact case/trailing-space safe).
	p, ok, err := store.GetDisclosureByScope(ctx, 7, "appdb", "public", "orders", "id")
	if err != nil || !ok || p.Mode != model.ResultDisclosureRawCopyAllowed {
		t.Fatalf("GetDisclosureByScope = (%+v, %v, %v)", p, ok, err)
	}
	if _, ok, _ := store.GetDisclosureByScope(ctx, 7, "appdb", "public", "orders ", "id"); ok {
		t.Fatal("trailing-space key must not match canonical key")
	}

	// Credentials batch preserves invalid marker.
	creds, invalid, err := store.ListCredentialsByResourceIDs(ctx, []uint64{7, 8, 999})
	if err != nil || len(creds[7]) != 1 || !invalid[8] || len(creds[999]) != 0 {
		t.Fatalf("ListCredentialsByResourceIDs = (%+v, %+v, %v)", creds, invalid, err)
	}

	// SearchResourceIDs matches case-insensitively across name, displayName, IP, FQDN.
	ids, err := store.SearchResourceIDs(ctx, "10.0.1")
	if err != nil || len(ids) != 1 || ids[0] != 101 {
		t.Fatalf("SearchResourceIDs(10.0.1) = (%v, %v), want [101]", ids, err)
	}
	ids, err = store.SearchResourceIDs(ctx, "BILLING.INTERNAL")
	if err != nil || len(ids) != 1 || ids[0] != 102 {
		t.Fatalf("SearchResourceIDs(BILLING.INTERNAL) = (%v, %v), want [102]", ids, err)
	}
}

func TestStore_MarkUsedDebouncing(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	store := NewStaticStore(&Snapshot{}, WithMarkUsedDebounce(30*time.Second))
	defer store.Close()

	// First use with nil snapshot last_used_at MUST persist immediately.
	if !store.ShouldPersistMarkUsed(10, now) {
		t.Fatal("first use with nil last_used_at must persist")
	}
	store.RecordMarkUsed(10, now)

	// Repeat uses within 30s debounce window skip redundant DB writes.
	if store.ShouldPersistMarkUsed(10, now.Add(10*time.Second)) {
		t.Fatal("repeat use within debounce window should skip persist")
	}
	if store.ShouldPersistMarkUsed(10, now.Add(29*time.Second)) {
		t.Fatal("repeat use at 29s should skip persist")
	}

	// At/after 30s, persist again.
	if !store.ShouldPersistMarkUsed(10, now.Add(30*time.Second)) {
		t.Fatal("use at 30s debounce boundary must persist")
	}
}

func TestStore_ConcurrentSwapAndReadLinearizable(t *testing.T) {
	t.Parallel()

	s1 := &Snapshot{
		Epoch: 1,
		UsersByID: map[uint64]model.UserCredential{
			1: {ID: 1, RoleName: "admin", IsActive: true, AuthorizationVersion: 1},
		},
	}
	store := NewStaticStore(s1)
	defer store.Close()

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := context.Background()
			for {
				select {
				case <-stop:
					return
				default:
					u, ok, err := store.GetUserByID(ctx, 1)
					if err != nil || !ok {
						t.Errorf("GetUserByID = (%+v, %v, %v)", u, ok, err)
						return
					}
				}
			}
		}()
	}

	// Publish deactivated user snapshot atomically (RCU swap).
	s2 := &Snapshot{
		Epoch: 2,
		UsersByID: map[uint64]model.UserCredential{
			1: {ID: 1, RoleName: "admin", IsActive: false, AuthorizationVersion: 2},
		},
	}
	store.snap.Store(s2)
	store.localVersion.Add(1)

	// Immediately after swap, reader MUST observe IsActive=false and version=2.
	u, ok, err := store.GetUserByID(context.Background(), 1)
	if err != nil || !ok || u.IsActive || u.AuthorizationVersion != 2 {
		t.Fatalf("post-swap read stale: (%+v, %v, %v)", u, ok, err)
	}

	close(stop)
	wg.Wait()
}

func BenchmarkStore_GetUserByID(b *testing.B) {
	store := NewStaticStore(&Snapshot{
		Epoch: 1,
		UsersByID: map[uint64]model.UserCredential{
			1: {ID: 1, Email: "admin@example.com", RoleName: "admin", IsActive: true, AuthorizationVersion: 1},
		},
	})
	defer store.Close()
	ctx := context.Background()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			u, ok, err := store.GetUserByID(ctx, 1)
			if err != nil || !ok || !u.IsActive {
				b.Fatal("unexpected user lookup failure")
			}
		}
	})
}

func BenchmarkStore_GetDisclosureByScope(b *testing.B) {
	store := NewStaticStore(&Snapshot{
		Epoch: 1,
		DisclosureByScope: map[DisclosureScopeKey]model.ResultDisclosurePolicy{
			{TargetResourceID: 7, DatabaseName: "appdb", SchemaName: "public", ObjectName: "orders", ColumnName: "id"}: {
				ID: 1, TargetResourceID: 7, DatabaseName: "appdb", SchemaName: "public", ObjectName: "orders", ColumnName: "id", Mode: model.ResultDisclosureRawCopyAllowed,
			},
		},
	})
	defer store.Close()
	ctx := context.Background()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			p, ok, err := store.GetDisclosureByScope(ctx, 7, "appdb", "public", "orders", "id")
			if err != nil || !ok || p.Mode != model.ResultDisclosureRawCopyAllowed {
				b.Fatal("unexpected disclosure lookup failure")
			}
		}
	})
}

func BenchmarkStore_SearchResourceIDs_1000Resources(b *testing.B) {
	docs := make([]ResourceSearchDoc, 1000)
	for i := range docs {
		docs[i] = ResourceSearchDoc{
			ID: uint64(i + 1),
			TermsLower: []string{
				"prod-service-node-" + string(rune('a'+(i%26))),
				"10.20.30." + string(rune('0'+(i%10))),
			},
		}
	}
	docs[777].TermsLower = append(docs[777].TermsLower, "payments-ledger-primary.internal")
	store := NewStaticStore(&Snapshot{Epoch: 1, SearchDocs: docs})
	defer store.Close()
	ctx := context.Background()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			ids, err := store.SearchResourceIDs(ctx, "payments-ledger")
			if err != nil || len(ids) != 1 || ids[0] != 778 {
				b.Fatalf("unexpected search result: %v %v", ids, err)
			}
		}
	})
}
