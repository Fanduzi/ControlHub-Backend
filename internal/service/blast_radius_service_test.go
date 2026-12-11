package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type fakeBlastRadiusRepo struct {
	resources map[uint64]*model.Resource
	relations []model.ResourceRelation
	envs      map[uint64]model.Environment
	teams     map[uint64]model.TeamSummary
	catalogs  map[uint64]*model.GitServiceCatalog
}

func (f *fakeBlastRadiusRepo) GetResourceContext(_ context.Context, id uint64) (*model.Resource, error) {
	r, ok := f.resources[id]
	if !ok {
		return nil, ErrResourceNotFound
	}
	cp := *r
	return &cp, nil
}

func (f *fakeBlastRadiusRepo) GetResourcesByIDsContext(_ context.Context, ids []uint64) (map[uint64]*model.Resource, error) {
	out := make(map[uint64]*model.Resource, len(ids))
	for _, id := range ids {
		if r, ok := f.resources[id]; ok {
			cp := *r
			out[id] = &cp
		}
	}
	return out, nil
}

func (f *fakeBlastRadiusRepo) ListBlastRadiusRelationsByResourceIDs(_ context.Context, ids []uint64, limit int) ([]model.ResourceRelation, error) {
	in := make(map[uint64]struct{}, len(ids))
	for _, id := range ids {
		in[id] = struct{}{}
	}
	out := make([]model.ResourceRelation, 0)
	for _, rel := range f.relations {
		match := false
		switch rel.RelationType {
		case model.RelationTypeDependsOn, model.RelationTypeRunsOn, model.RelationTypePointsTo, model.RelationTypeFronts:
			_, match = in[rel.ToResourceID]
		case model.RelationTypeMemberOf, model.RelationTypeReplicatesTo, model.RelationTypeManages:
			_, match = in[rel.FromResourceID]
		}
		if match {
			out = append(out, rel)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (f *fakeBlastRadiusRepo) GetEnvironmentsByIDs(_ context.Context, ids []uint64) (map[uint64]model.Environment, error) {
	out := make(map[uint64]model.Environment, len(ids))
	for _, id := range ids {
		if env, ok := f.envs[id]; ok {
			out[id] = env
		}
	}
	return out, nil
}

func (f *fakeBlastRadiusRepo) GetTeamsByOwnerIDs(_ context.Context, ownerIDs []uint64) (map[uint64]model.TeamSummary, error) {
	out := make(map[uint64]model.TeamSummary, len(ownerIDs))
	for _, oid := range ownerIDs {
		if team, ok := f.teams[oid]; ok {
			out[oid] = team
		}
	}
	return out, nil
}

func (f *fakeBlastRadiusRepo) GetGitCatalogProvenanceByResourceIDs(_ context.Context, ids []uint64) (map[uint64]*model.GitServiceCatalog, error) {
	out := make(map[uint64]*model.GitServiceCatalog, len(ids))
	for _, id := range ids {
		if cat, ok := f.catalogs[id]; ok {
			out[id] = cat
		}
	}
	return out, nil
}

type fixedServiceClock struct{ now time.Time }

func (c fixedServiceClock) Now() time.Time { return c.now }

func TestBlastRadius_DirectionPropagationCyclesAndProvenance(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	archivedAt := now.Add(-time.Hour)
	owner1 := uint64(10)
	owner2 := uint64(20)

	repo := &fakeBlastRadiusRepo{
		resources: map[uint64]*model.Resource{
			1: {ID: 1, ResourceType: model.ResourceTypeDatabaseInstance, Name: "db-primary", DisplayName: "DB Primary", EnvironmentID: 1, OwnerID: owner1},
			2: {ID: 2, ResourceType: model.ResourceTypeDatabaseInstance, Name: "db-replica", DisplayName: "DB Replica", EnvironmentID: 1, OwnerID: owner1},
			3: {ID: 3, ResourceType: model.ResourceTypeService, Name: "orders-api", DisplayName: "Orders API", EnvironmentID: 1, OwnerID: owner1},
			4: {ID: 4, ResourceType: model.ResourceTypeService, Name: "analytics-svc", DisplayName: "Analytics Service", EnvironmentID: 2, OwnerID: owner2},
			5: {ID: 5, ResourceType: model.ResourceTypeDatabaseProxy, Name: "proxysql-standby", DisplayName: "ProxySQL Standby", EnvironmentID: 1, OwnerID: owner1, ProfileSummary: &model.ProfileSummary{Role: "standby"}},
			6: {ID: 6, ResourceType: model.ResourceTypeControlPlaneComponent, Name: "orchestrator-01", DisplayName: "Orchestrator", EnvironmentID: 1, OwnerID: owner1},
			7: {ID: 7, ResourceType: model.ResourceTypeDatabaseCluster, Name: "orders-cluster", DisplayName: "Orders Cluster", EnvironmentID: 1, OwnerID: owner1},
			8: {ID: 8, ResourceType: model.ResourceTypeService, Name: "checkout-api", DisplayName: "Checkout API", EnvironmentID: 1, OwnerID: owner2},
			9: {ID: 9, ResourceType: model.ResourceTypeService, Name: "archived-svc", DisplayName: "Archived", EnvironmentID: 1, OwnerID: owner1, ArchivedAt: &archivedAt},
		},
		relations: []model.ResourceRelation{
			// Reverse hard: orders-api depends_on db-primary (managed by Git catalog!)
			{ID: 101, FromResourceID: 3, ToResourceID: 1, RelationType: model.RelationTypeDependsOn, CreatedAt: now.Add(-2 * time.Hour)},
			// Reverse failover: standby proxy fronts db-primary
			{ID: 102, FromResourceID: 5, ToResourceID: 1, RelationType: model.RelationTypeFronts, CreatedAt: now.Add(-30 * time.Minute)},
			// Forward degraded + cycle: db-primary replicates_to db-replica AND cycle back to db-primary
			{ID: 103, FromResourceID: 1, ToResourceID: 2, RelationType: model.RelationTypeReplicatesTo, CreatedAt: now.Add(-time.Hour)},
			{ID: 104, FromResourceID: 2, ToResourceID: 1, RelationType: model.RelationTypeReplicatesTo, CreatedAt: now.Add(-time.Hour)},
			// Reverse depends_on replica: MUST stay degraded (never re-propagate hard!)
			{ID: 105, FromResourceID: 4, ToResourceID: 2, RelationType: model.RelationTypeDependsOn, CreatedAt: now.Add(-10 * time.Minute)},
			// Archived dependent: MUST be skipped
			{ID: 106, FromResourceID: 9, ToResourceID: 1, RelationType: model.RelationTypeDependsOn, CreatedAt: now.Add(-5 * time.Minute)},
			// Orchestrator manages cluster (risk) -> checkout-api depends_on cluster (MUST NOT propagate from risk!)
			{ID: 107, FromResourceID: 6, ToResourceID: 7, RelationType: model.RelationTypeManages, CreatedAt: now.Add(-45 * time.Minute)},
			{ID: 108, FromResourceID: 8, ToResourceID: 7, RelationType: model.RelationTypeDependsOn, CreatedAt: now.Add(-15 * time.Minute)},
		},
		envs: map[uint64]model.Environment{
			1: {ID: 1, Name: "Production", Slug: "prod", Tier: model.EnvironmentTierProduction},
			2: {ID: 2, Name: "Staging", Slug: "staging", Tier: model.EnvironmentTierStaging},
		},
		teams: map[uint64]model.TeamSummary{
			owner1: {ID: 100, Slug: "core-data", Name: "Core Data", OwnerID: &owner1},
			owner2: {ID: 200, Slug: "analytics", Name: "Analytics", OwnerID: &owner2},
		},
		catalogs: map[uint64]*model.GitServiceCatalog{
			3: {DatabaseResourceID: 1, LastSuccessAt: now.Add(-120 * time.Second)},
		},
	}

	svc := NewBlastRadiusService(repo, fixedServiceClock{now: now})

	t.Run("db-primary failure propagates hard/failover/degraded without re-propagating hard through degraded", func(t *testing.T) {
		resp, err := svc.Analyze(context.Background(), 1, 4)
		if err != nil {
			t.Fatalf("Analyze(1): %v", err)
		}
		if resp.HighestTier == nil || *resp.HighestTier != model.EnvironmentTierProduction {
			t.Fatalf("highestTier = %v, want production", resp.HighestTier)
		}
		nodeByID := map[uint64]model.BlastRadiusNode{}
		for _, n := range resp.Nodes {
			nodeByID[n.ID] = n
		}
		if _, hasArchived := nodeByID[9]; hasArchived {
			t.Fatal("archived node 9 must be skipped")
		}
		if nodeByID[3].ImpactKind != model.BlastRadiusImpactHard || nodeByID[3].Hop != 1 {
			t.Fatalf("orders-api node = %+v, want hard hop 1", nodeByID[3])
		}
		if nodeByID[5].ImpactKind != model.BlastRadiusImpactFailover {
			t.Fatalf("standby proxy node = %+v, want failover", nodeByID[5])
		}
		if nodeByID[2].ImpactKind != model.BlastRadiusImpactDegraded {
			t.Fatalf("replica node = %+v, want degraded", nodeByID[2])
		}
		// Critical [W2-P0-6] invariant: analytics-svc depends on degraded replica -> MUST remain degraded, NEVER hard!
		if nodeByID[4].ImpactKind != model.BlastRadiusImpactDegraded || nodeByID[4].Hop != 2 {
			t.Fatalf("analytics-svc through degraded replica = %+v, want degraded hop 2", nodeByID[4])
		}
		// Verify Git catalog provenance on edge 101 vs manual on edge 105.
		edgeByID := map[uint64]model.BlastRadiusEdge{}
		for _, e := range resp.Edges {
			edgeByID[e.ID] = e
		}
		if edgeByID[101].Provenance != model.BlastRadiusProvenanceGitCatalogSync || edgeByID[101].DependencyAgeSeconds != 120 {
			t.Fatalf("edge 101 provenance/age = (%q, %d), want (git_catalog_sync, 120)", edgeByID[101].Provenance, edgeByID[101].DependencyAgeSeconds)
		}
		if edgeByID[105].Provenance != model.BlastRadiusProvenanceManual || edgeByID[105].DependencyAgeSeconds != 600 {
			t.Fatalf("edge 105 provenance/age = (%q, %d), want (manual, 600)", edgeByID[105].Provenance, edgeByID[105].DependencyAgeSeconds)
		}
	})

	t.Run("orchestrator failure marks managed cluster as risk and NEVER cascades to cluster dependents", func(t *testing.T) {
		resp, err := svc.Analyze(context.Background(), 6, 4)
		if err != nil {
			t.Fatalf("Analyze(6): %v", err)
		}
		nodeByID := map[uint64]model.BlastRadiusNode{}
		for _, n := range resp.Nodes {
			nodeByID[n.ID] = n
		}
		if nodeByID[7].ImpactKind != model.BlastRadiusImpactRisk || nodeByID[7].Hop != 1 {
			t.Fatalf("managed cluster = %+v, want risk hop 1", nodeByID[7])
		}
		if _, leaked := nodeByID[8]; leaked {
			t.Fatalf("checkout-api (8) must NOT be impacted by orchestrator risk edge; nodes=%+v", resp.Nodes)
		}
		if len(resp.ImpactedServices) != 0 {
			t.Fatalf("impactedServices = %+v, want empty", resp.ImpactedServices)
		}
	})
}

func TestBlastRadius_AccessScopeRedactionAndBoundaryStop(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	envStg := uint64(2)
	ownerA := uint64(10)
	ownerB := uint64(20)

	repo := &fakeBlastRadiusRepo{
		resources: map[uint64]*model.Resource{
			1: {ID: 1, ResourceType: model.ResourceTypeDatabaseInstance, Name: "stg-db", DisplayName: "Staging DB", EnvironmentID: envStg, OwnerID: ownerA},
			2: {ID: 2, ResourceType: model.ResourceTypeService, Name: "secret-prod-svc", DisplayName: "Secret Prod Service", EnvironmentID: 1, OwnerID: ownerB},
			3: {ID: 3, ResourceType: model.ResourceTypeDomainName, Name: "secret-prod-domain", DisplayName: "Secret Domain", EnvironmentID: 1, OwnerID: ownerB},
		},
		relations: []model.ResourceRelation{
			{ID: 1, FromResourceID: 2, ToResourceID: 1, RelationType: model.RelationTypeDependsOn, CreatedAt: now},
			{ID: 2, FromResourceID: 3, ToResourceID: 2, RelationType: model.RelationTypePointsTo, CreatedAt: now},
		},
		envs: map[uint64]model.Environment{
			1: {ID: 1, Name: "Production", Slug: "prod", Tier: model.EnvironmentTierProduction},
			2: {ID: 2, Name: "Staging", Slug: "staging", Tier: model.EnvironmentTierStaging},
		},
		teams: map[uint64]model.TeamSummary{
			ownerA: {ID: 10, Slug: "team-a", Name: "Team A", OwnerID: &ownerA},
			ownerB: {ID: 20, Slug: "team-b", Name: "Team B", OwnerID: &ownerB},
		},
	}

	svc := NewBlastRadiusService(repo, fixedServiceClock{now: now})
	scopedCtx := model.WithAccessScope(context.Background(), model.ScopedAccessScope([]model.AccessScopeRule{
		{EnvironmentID: &envStg, OwnerID: &ownerA},
	}))

	// Out-of-scope root MUST return 404 (ErrResourceNotFound).
	if _, err := svc.Analyze(scopedCtx, 2, 4); !errors.Is(err, ErrResourceNotFound) {
		t.Fatalf("out-of-scope root err = %v, want ErrResourceNotFound", err)
	}

	// In-scope root (1) hits out-of-scope neighbor (2):
	// - emits stub {id: 2, resourceType: service, restricted: true} ONLY (no name/env/tier/owner)
	// - stops BFS so node 3 is NEVER visited
	// - restrictedImpactedCount=1, scopeTruncated=true
	// - impactedServices, impactedTeams, highestTier strictly exclude restricted nodes!
	resp, err := svc.Analyze(scopedCtx, 1, 4)
	if err != nil {
		t.Fatalf("Analyze(1) scoped: %v", err)
	}
	if !resp.ScopeTruncated || resp.RestrictedImpactedCount != 1 {
		t.Fatalf("scopeTruncated=%v restrictedCount=%d, want true, 1", resp.ScopeTruncated, resp.RestrictedImpactedCount)
	}
	if resp.HighestTier != nil {
		t.Fatalf("highestTier = %q, want nil (must not leak production tier from restricted node)", *resp.HighestTier)
	}
	if len(resp.ImpactedServices) != 0 || len(resp.ImpactedTeams) != 0 {
		t.Fatalf("restricted node leaked into summary: services=%+v teams=%+v", resp.ImpactedServices, resp.ImpactedTeams)
	}
	if len(resp.Nodes) != 2 {
		t.Fatalf("nodes len = %d, want 2 (root + stub, stopped before node 3): %+v", len(resp.Nodes), resp.Nodes)
	}
	stub := resp.Nodes[1]
	if stub.ID != 2 || !stub.Restricted || stub.ResourceType != model.ResourceTypeService ||
		stub.Name != "" || stub.DisplayName != "" || stub.EnvironmentID != 0 || stub.EnvironmentTier != "" || stub.OwnerID != 0 {
		t.Fatalf("restricted stub leaked fields: %+v", stub)
	}
}

func TestBlastRadiusAnalyzePersonalMFAFailClosedOnMissingOrEmptyNeighborEnv(t *testing.T) {
	now := time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC)
	personalUnenrolledCtx := WithPersonalMachineCaller(
		WithActorMFAState(context.Background(), false, true),
		42, 77,
	)

	t.Run("missing neighbor env entry fails closed as production", func(t *testing.T) {
		repo := &fakeBlastRadiusRepo{
			resources: map[uint64]*model.Resource{
				1: {ID: 1, ResourceType: model.ResourceTypeService, Name: "stg-root", EnvironmentID: 1, OwnerID: 1, LifecycleStatus: string(model.LifecycleStatusRunning)},
				2: {ID: 2, ResourceType: model.ResourceTypeService, Name: "orphan-env-caller", EnvironmentID: 99, OwnerID: 1, LifecycleStatus: string(model.LifecycleStatusRunning)},
			},
			relations: []model.ResourceRelation{
				{ID: 10, FromResourceID: 2, ToResourceID: 1, RelationType: model.RelationTypeDependsOn, CreatedAt: now},
			},
			envs: map[uint64]model.Environment{
				1: {ID: 1, Slug: "staging", Name: "Staging", Tier: model.EnvironmentTierStaging},
				// Environment 99 intentionally missing from envMap.
			},
		}
		svc := NewBlastRadiusService(repo, fixedServiceClock{now: now})
		if _, err := svc.Analyze(personalUnenrolledCtx, 1, 4); !errors.Is(err, ErrMFAEnrollmentRequired) {
			t.Fatalf("missing neighbor env err = %v, want ErrMFAEnrollmentRequired", err)
		}
	})

	t.Run("empty neighbor env tier fails closed via EffectiveTier", func(t *testing.T) {
		repo := &fakeBlastRadiusRepo{
			resources: map[uint64]*model.Resource{
				1: {ID: 1, ResourceType: model.ResourceTypeService, Name: "stg-root", EnvironmentID: 1, OwnerID: 1, LifecycleStatus: string(model.LifecycleStatusRunning)},
				2: {ID: 2, ResourceType: model.ResourceTypeService, Name: "custom-tier-caller", EnvironmentID: 2, OwnerID: 1, LifecycleStatus: string(model.LifecycleStatusRunning)},
			},
			relations: []model.ResourceRelation{
				{ID: 11, FromResourceID: 2, ToResourceID: 1, RelationType: model.RelationTypeDependsOn, CreatedAt: now},
			},
			envs: map[uint64]model.Environment{
				1: {ID: 1, Slug: "staging", Name: "Staging", Tier: model.EnvironmentTierStaging},
				2: {ID: 2, Slug: "custom-unknown", Name: "Custom", Tier: ""},
			},
		}
		svc := NewBlastRadiusService(repo, fixedServiceClock{now: now})
		if _, err := svc.Analyze(personalUnenrolledCtx, 1, 4); !errors.Is(err, ErrMFAEnrollmentRequired) {
			t.Fatalf("empty neighbor tier err = %v, want ErrMFAEnrollmentRequired", err)
		}
	})

	t.Run("explicit staging neighbor succeeds without MFA", func(t *testing.T) {
		repo := &fakeBlastRadiusRepo{
			resources: map[uint64]*model.Resource{
				1: {ID: 1, ResourceType: model.ResourceTypeService, Name: "stg-root", EnvironmentID: 1, OwnerID: 1, LifecycleStatus: string(model.LifecycleStatusRunning)},
				2: {ID: 2, ResourceType: model.ResourceTypeService, Name: "stg-caller", EnvironmentID: 1, OwnerID: 1, LifecycleStatus: string(model.LifecycleStatusRunning)},
			},
			relations: []model.ResourceRelation{
				{ID: 12, FromResourceID: 2, ToResourceID: 1, RelationType: model.RelationTypeDependsOn, CreatedAt: now},
			},
			envs: map[uint64]model.Environment{
				1: {ID: 1, Slug: "staging", Name: "Staging", Tier: model.EnvironmentTierStaging},
			},
		}
		svc := NewBlastRadiusService(repo, fixedServiceClock{now: now})
		resp, err := svc.Analyze(personalUnenrolledCtx, 1, 4)
		if err != nil {
			t.Fatalf("staging neighbor err = %v, want nil", err)
		}
		if resp.HighestTier == nil || *resp.HighestTier != model.EnvironmentTierStaging {
			t.Fatalf("highestTier = %v, want staging", resp.HighestTier)
		}
	})
}
