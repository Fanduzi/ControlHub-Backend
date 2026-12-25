package service

import (
	"context"
	"slices"
	"sort"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const (
	DefaultBlastRadiusDepth = 4
	BlastRadiusNodeCap      = TopologyNodeCap // 200
	BlastRadiusEdgeCap      = TopologyEdgeCap // 400
)

// BlastRadiusRepository is the dedicated consumer-owned persistence contract for
// per-relation-type impact traversal, environment/team summaries, and edge provenance.
type BlastRadiusRepository interface {
	GetResourceContext(ctx context.Context, id uint64) (*model.Resource, error)
	GetResourcesByIDsContext(ctx context.Context, ids []uint64) (map[uint64]*model.Resource, error)
	ListBlastRadiusRelationsByResourceIDs(ctx context.Context, ids []uint64, limit int) ([]model.ResourceRelation, error)
	GetEnvironmentsByIDs(ctx context.Context, ids []uint64) (map[uint64]model.Environment, error)
	GetTeamsByOwnerIDs(ctx context.Context, ownerIDs []uint64) (map[uint64]model.TeamSummary, error)
	GetGitCatalogProvenanceByResourceIDs(ctx context.Context, resourceIDs []uint64) (map[uint64]*model.GitServiceCatalog, error)
}

// BlastRadiusService computes directional, per-relation-type impact graphs with
// non-repropagation of degraded/risk impacts ([W2-P0-6]) and strict AccessScope
// boundary redaction ([W2-P0-7]).
type BlastRadiusService struct {
	repo  BlastRadiusRepository
	clock Clock
}

// NewBlastRadiusService constructs a BlastRadiusService.
func NewBlastRadiusService(repo BlastRadiusRepository, clock Clock) *BlastRadiusService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &BlastRadiusService{repo: repo, clock: clock}
}

// Analyze computes the blast radius if rootID fails, traversing up to depth hops
// (default 4, max 32). Out-of-scope roots return ErrResourceNotFound (404).
func (s *BlastRadiusService) Analyze(ctx context.Context, rootID uint64, depth int) (*model.BlastRadiusResponse, error) {
	if rootID == 0 {
		return nil, ErrResourceNotFound
	}
	if depth == 0 {
		depth = DefaultBlastRadiusDepth
	}
	if depth < 1 || depth > MaxTopologyDepth {
		return nil, ErrInvalidDepth
	}

	scope, hasScope := model.AccessScopeFromContext(ctx)
	restrictedScope := hasScope && !scope.Unrestricted

	root, err := s.repo.GetResourceContext(ctx, rootID)
	if err != nil {
		return nil, err
	}
	if root == nil || root.IsArchived() {
		return nil, ErrResourceNotFound
	}
	if restrictedScope && !scope.Allows(root.EnvironmentID, root.OwnerID) {
		return nil, ErrResourceNotFound
	}
	if IsPersonalMachineContext(ctx) {
		var rootTier *string
		if root.EnvironmentID > 0 {
			rootEnvs, envErr := s.repo.GetEnvironmentsByIDs(ctx, []uint64{root.EnvironmentID})
			if envErr != nil {
				return nil, envErr
			}
			if env, ok := rootEnvs[root.EnvironmentID]; ok {
				t := env.EffectiveTier()
				rootTier = &t
			}
		}
		if err := RequirePersonalMFAForProductionTier(ctx, rootTier); err != nil {
			return nil, err
		}
	}

	type frontierItem struct {
		id     uint64
		impact model.BlastRadiusImpactKind
	}

	nodeSet := map[uint64]*model.Resource{root.ID: root}
	restrictedSet := map[uint64]bool{}
	hopMap := map[uint64]int{root.ID: 0}
	impactMap := map[uint64]model.BlastRadiusImpactKind{root.ID: model.BlastRadiusImpactRoot}
	edgeMap := map[uint64]model.ResourceRelation{}
	edgeImpactMap := map[uint64]model.BlastRadiusImpactKind{}

	truncated := false
	scopeTruncated := false
	frontier := []frontierItem{{id: root.ID, impact: model.BlastRadiusImpactHard}}

	for hop := 0; hop < depth; hop++ {
		if len(frontier) == 0 {
			break
		}
		frontierByID := make(map[uint64]model.BlastRadiusImpactKind, len(frontier))
		frontierIDs := make([]uint64, 0, len(frontier))
		for _, f := range frontier {
			if existing, ok := frontierByID[f.id]; !ok || impactRank(f.impact) > impactRank(existing) {
				frontierByID[f.id] = f.impact
			}
		}
		for id := range frontierByID {
			frontierIDs = append(frontierIDs, id)
		}
		sort.Slice(frontierIDs, func(i, j int) bool { return frontierIDs[i] < frontierIDs[j] })

		remainingEdges := BlastRadiusEdgeCap - len(edgeMap)
		if remainingEdges <= 0 {
			truncated = true
			break
		}
		relations, err := s.repo.ListBlastRadiusRelationsByResourceIDs(ctx, frontierIDs, remainingEdges+1)
		if err != nil {
			return nil, err
		}
		if len(relations) > remainingEdges {
			truncated = true
			relations = relations[:remainingEdges]
		}
		sortBlastRadiusRelations(relations)

		pendingIDs := make([]uint64, 0)
		pendingSeen := map[uint64]struct{}{}
		for _, rel := range relations {
			_, neighborID, ok := blastRadiusStep(rel, frontierByID)
			if !ok || neighborID == 0 {
				continue
			}
			if _, seen := nodeSet[neighborID]; seen {
				continue
			}
			if _, dup := pendingSeen[neighborID]; dup {
				continue
			}
			pendingSeen[neighborID] = struct{}{}
			pendingIDs = append(pendingIDs, neighborID)
		}

		fetched := map[uint64]*model.Resource{}
		if len(pendingIDs) > 0 {
			fetchCtx := ctx
			if restrictedScope {
				// Fetch neighbor metadata to produce B5/W2-P0-7 redacted stubs
				// ({id, resourceType, hop, impactKind, restricted: true}) while
				// strictly excluding out-of-scope details from the response.
				fetchCtx = model.WithAccessScope(ctx, model.UnrestrictedAccessScope())
			}
			var fetchErr error
			fetched, fetchErr = s.repo.GetResourcesByIDsContext(fetchCtx, pendingIDs)
			if fetchErr != nil {
				return nil, fetchErr
			}
		}

		nextFrontierMap := map[uint64]model.BlastRadiusImpactKind{}
		for _, rel := range relations {
			srcID, neighborID, ok := blastRadiusStep(rel, frontierByID)
			if !ok || neighborID == 0 || neighborID == root.ID {
				continue
			}
			srcImpact := frontierByID[srcID]
			// [W2-P0-6]: risk nodes never cascade further.
			if srcImpact == model.BlastRadiusImpactRisk {
				continue
			}

			_, edgeSeen := edgeMap[rel.ID]
			res, nodeSeen := nodeSet[neighborID]
			if !nodeSeen {
				var found bool
				res, found = fetched[neighborID]
				if !found || res == nil || res.IsArchived() {
					continue
				}
			} else if res.IsArchived() {
				continue
			}

			if !edgeSeen && len(edgeMap) >= BlastRadiusEdgeCap {
				truncated = true
				continue
			}
			if !nodeSeen && len(nodeSet) >= BlastRadiusNodeCap {
				truncated = true
				continue
			}

			isRestrictedNeighbor := restrictedSet[neighborID] || (!nodeSeen && restrictedScope && !scope.Allows(res.EnvironmentID, res.OwnerID))
			rawEdgeImpact := classifyBlastRadiusEdgeImpact(rel, res, isRestrictedNeighbor)
			effectiveImpact := combineBlastRadiusImpact(srcImpact, rawEdgeImpact)

			if !nodeSeen {
				if isRestrictedNeighbor {
					nodeSet[neighborID] = &model.Resource{
						ID:           res.ID,
						ResourceType: res.ResourceType,
					}
					restrictedSet[neighborID] = true
					scopeTruncated = true
				} else {
					nodeSet[neighborID] = res
				}
				hopMap[neighborID] = hop + 1
				impactMap[neighborID] = effectiveImpact
				// Expand only visible, non-risk impacted nodes.
				if !isRestrictedNeighbor && effectiveImpact != model.BlastRadiusImpactRisk {
					if prev, exists := nextFrontierMap[neighborID]; !exists || impactRank(effectiveImpact) > impactRank(prev) {
						nextFrontierMap[neighborID] = effectiveImpact
					}
				}
			} else {
				// If revisited via a stronger impact path (within cycle-safe lattice),
				// upgrade node impact and re-expand if visible and non-risk.
				if impactRank(effectiveImpact) > impactRank(impactMap[neighborID]) {
					impactMap[neighborID] = effectiveImpact
					if !restrictedSet[neighborID] && effectiveImpact != model.BlastRadiusImpactRisk {
						if prev, exists := nextFrontierMap[neighborID]; !exists || impactRank(effectiveImpact) > impactRank(prev) {
							nextFrontierMap[neighborID] = effectiveImpact
						}
					}
				}
			}

			if !edgeSeen {
				edgeMap[rel.ID] = rel
				edgeImpactMap[rel.ID] = effectiveImpact
			} else if impactRank(effectiveImpact) > impactRank(edgeImpactMap[rel.ID]) {
				edgeImpactMap[rel.ID] = effectiveImpact
			}
		}

		nextFrontier := make([]frontierItem, 0, len(nextFrontierMap))
		for id, imp := range nextFrontierMap {
			nextFrontier = append(nextFrontier, frontierItem{id: id, impact: imp})
		}
		frontier = nextFrontier
	}

	// Batch-load environments, teams, and Git catalog provenance strictly for VISIBLE nodes.
	visibleEnvIDs := make([]uint64, 0)
	visibleOwnerIDs := make([]uint64, 0)
	visibleServiceIDs := make([]uint64, 0)
	envSeen := map[uint64]struct{}{}
	ownerSeen := map[uint64]struct{}{}
	for id, res := range nodeSet {
		if restrictedSet[id] {
			continue
		}
		if res.EnvironmentID > 0 {
			if _, ok := envSeen[res.EnvironmentID]; !ok {
				envSeen[res.EnvironmentID] = struct{}{}
				visibleEnvIDs = append(visibleEnvIDs, res.EnvironmentID)
			}
		}
		if id != root.ID && res.OwnerID > 0 {
			if _, ok := ownerSeen[res.OwnerID]; !ok {
				ownerSeen[res.OwnerID] = struct{}{}
				visibleOwnerIDs = append(visibleOwnerIDs, res.OwnerID)
			}
		}
		if res.ResourceType == model.ResourceTypeService {
			visibleServiceIDs = append(visibleServiceIDs, id)
		}
	}

	envMap, err := s.repo.GetEnvironmentsByIDs(ctx, visibleEnvIDs)
	if err != nil {
		return nil, err
	}
	teamByOwner, err := s.repo.GetTeamsByOwnerIDs(ctx, visibleOwnerIDs)
	if err != nil {
		return nil, err
	}
	catalogByService, err := s.repo.GetGitCatalogProvenanceByResourceIDs(ctx, visibleServiceIDs)
	if err != nil {
		return nil, err
	}

	nodes := make([]model.BlastRadiusNode, 0, len(nodeSet))
	impactedServices := make([]model.BlastRadiusImpactedService, 0)
	impactedTeamsMap := map[uint64]model.BlastRadiusImpactedTeam{}
	restrictedCount := 0
	var highestTierRank int
	var highestTierVal string

	for id, res := range nodeSet {
		if restrictedSet[id] {
			restrictedCount++
			nodes = append(nodes, model.BlastRadiusNode{
				ID:           id,
				ResourceType: res.ResourceType,
				Hop:          hopMap[id],
				ImpactKind:   impactMap[id],
				Restricted:   true,
			})
			continue
		}

		env, hasEnv := envMap[res.EnvironmentID]
		effTier := model.EnvironmentTierProduction
		if hasEnv {
			effTier = env.EffectiveTier()
		}
		node := model.BlastRadiusNode{
			ID:              id,
			ResourceType:    res.ResourceType,
			Hop:             hopMap[id],
			ImpactKind:      impactMap[id],
			ResourceSubtype: res.ResourceSubtype,
			Name:            res.Name,
			DisplayName:     res.DisplayName,
			EnvironmentID:   res.EnvironmentID,
			EnvironmentSlug: env.Slug,
			EnvironmentTier: effTier,
			OwnerID:         res.OwnerID,
			HealthStatus:    res.HealthStatus,
			LifecycleStatus: res.LifecycleStatus,
		}
		nodes = append(nodes, node)

		if id == root.ID {
			continue
		}
		if IsPersonalMachineContext(ctx) {
			if err := RequirePersonalMFAForProductionTier(ctx, &effTier); err != nil {
				return nil, err
			}
		}
		if rank := environmentTierRank(effTier); rank > highestTierRank {
			highestTierRank = rank
			highestTierVal = effTier
		}
		var owningTeamID *uint64
		if team, ok := teamByOwner[res.OwnerID]; ok {
			tid := team.ID
			owningTeamID = &tid
			impactedTeamsMap[team.ID] = model.BlastRadiusImpactedTeam{
				ID:   team.ID,
				Slug: team.Slug,
				Name: team.Name,
			}
		}
		if res.ResourceType == model.ResourceTypeService {
			impactedServices = append(impactedServices, model.BlastRadiusImpactedService{
				ID:              res.ID,
				Name:            res.Name,
				DisplayName:     res.DisplayName,
				EnvironmentID:   res.EnvironmentID,
				EnvironmentSlug: env.Slug,
				EnvironmentTier: effTier,
				Hop:             hopMap[id],
				ImpactKind:      impactMap[id],
				OwningTeamID:    owningTeamID,
			})
		}
	}

	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].Hop != nodes[j].Hop {
			return nodes[i].Hop < nodes[j].Hop
		}
		if impactRank(nodes[i].ImpactKind) != impactRank(nodes[j].ImpactKind) {
			return impactRank(nodes[i].ImpactKind) > impactRank(nodes[j].ImpactKind)
		}
		return nodes[i].ID < nodes[j].ID
	})
	sort.Slice(impactedServices, func(i, j int) bool {
		if impactedServices[i].Hop != impactedServices[j].Hop {
			return impactedServices[i].Hop < impactedServices[j].Hop
		}
		if impactRank(impactedServices[i].ImpactKind) != impactRank(impactedServices[j].ImpactKind) {
			return impactRank(impactedServices[i].ImpactKind) > impactRank(impactedServices[j].ImpactKind)
		}
		return impactedServices[i].ID < impactedServices[j].ID
	})

	impactedTeams := make([]model.BlastRadiusImpactedTeam, 0, len(impactedTeamsMap))
	for _, team := range impactedTeamsMap {
		impactedTeams = append(impactedTeams, team)
	}
	sort.Slice(impactedTeams, func(i, j int) bool {
		if impactedTeams[i].Slug != impactedTeams[j].Slug {
			return impactedTeams[i].Slug < impactedTeams[j].Slug
		}
		return impactedTeams[i].ID < impactedTeams[j].ID
	})

	nowUTC := s.clock.Now().UTC()
	edges := make([]model.BlastRadiusEdge, 0, len(edgeMap))
	for _, rel := range edgeMap {
		provenance := model.BlastRadiusProvenanceManual
		recordedAt := rel.CreatedAt.UTC()
		if rel.RelationType == model.RelationTypeDependsOn {
			if cat := catalogByService[rel.FromResourceID]; cat != nil {
				if cat.DatabaseResourceID == rel.ToResourceID || slices.Contains(cat.DependencyResourceIDs, rel.ToResourceID) {
					provenance = model.BlastRadiusProvenanceGitCatalogSync
					if !cat.LastSuccessAt.IsZero() {
						recordedAt = cat.LastSuccessAt.UTC()
					}
				}
			}
		}
		ageSecs := int64(0)
		if !recordedAt.IsZero() && nowUTC.After(recordedAt) {
			ageSecs = int64(nowUTC.Sub(recordedAt) / time.Second)
		}
		edges = append(edges, model.BlastRadiusEdge{
			ID:                   rel.ID,
			FromResourceID:       rel.FromResourceID,
			ToResourceID:         rel.ToResourceID,
			RelationType:         rel.RelationType,
			ImpactKind:           edgeImpactMap[rel.ID],
			Provenance:           provenance,
			RecordedAt:           recordedAt,
			DependencyAgeSeconds: ageSecs,
		})
	}
	sort.Slice(edges, func(i, j int) bool {
		if blastRadiusRelationOrder(edges[i].RelationType) != blastRadiusRelationOrder(edges[j].RelationType) {
			return blastRadiusRelationOrder(edges[i].RelationType) < blastRadiusRelationOrder(edges[j].RelationType)
		}
		if edges[i].FromResourceID != edges[j].FromResourceID {
			return edges[i].FromResourceID < edges[j].FromResourceID
		}
		if edges[i].ToResourceID != edges[j].ToResourceID {
			return edges[i].ToResourceID < edges[j].ToResourceID
		}
		return edges[i].ID < edges[j].ID
	})

	var highestTier *string
	if highestTierVal != "" {
		v := highestTierVal
		highestTier = &v
	}
	if highestTier != nil {
		if err := RequirePersonalMFAForProductionTier(ctx, highestTier); err != nil {
			return nil, err
		}
	}

	return &model.BlastRadiusResponse{
		RootResourceID:          root.ID,
		Depth:                   depth,
		HighestTier:             highestTier,
		ImpactedServices:        impactedServices,
		ImpactedTeams:           impactedTeams,
		RestrictedImpactedCount: restrictedCount,
		ScopeTruncated:          scopeTruncated,
		Truncated:               truncated,
		Nodes:                   nodes,
		Edges:                   edges,
	}, nil
}

// blastRadiusStep applies the per-relation-type impact direction table ([W2-P0-6]):
//   - Reverse (to -> from): depends_on, runs_on, points_to, fronts
//   - Forward (from -> to): member_of, replicates_to, manages
func blastRadiusStep(rel model.ResourceRelation, frontier map[uint64]model.BlastRadiusImpactKind) (srcID, neighborID uint64, ok bool) {
	switch rel.RelationType {
	case model.RelationTypeDependsOn, model.RelationTypeRunsOn, model.RelationTypePointsTo, model.RelationTypeFronts:
		if _, in := frontier[rel.ToResourceID]; in {
			return rel.ToResourceID, rel.FromResourceID, true
		}
	case model.RelationTypeMemberOf, model.RelationTypeReplicatesTo, model.RelationTypeManages:
		if _, in := frontier[rel.FromResourceID]; in {
			return rel.FromResourceID, rel.ToResourceID, true
		}
	}
	return 0, 0, false
}

func classifyBlastRadiusEdgeImpact(rel model.ResourceRelation, neighbor *model.Resource, restrictedNeighbor bool) model.BlastRadiusImpactKind {
	switch rel.RelationType {
	case model.RelationTypeDependsOn, model.RelationTypeRunsOn, model.RelationTypePointsTo:
		return model.BlastRadiusImpactHard
	case model.RelationTypeFronts:
		if !restrictedNeighbor && neighbor != nil && neighbor.ResourceType == model.ResourceTypeDatabaseProxy && databaseProxyRole(neighbor) == "standby" {
			return model.BlastRadiusImpactFailover
		}
		return model.BlastRadiusImpactHard
	case model.RelationTypeMemberOf, model.RelationTypeReplicatesTo:
		return model.BlastRadiusImpactDegraded
	case model.RelationTypeManages:
		return model.BlastRadiusImpactRisk
	default:
		return model.BlastRadiusImpactRisk
	}
}

// combineBlastRadiusImpact enforces monotonic attenuation: degraded/failover/risk
// upstream states NEVER escalate back to a hard outage downstream ([W2-P0-6]).
func combineBlastRadiusImpact(upstream, edgeKind model.BlastRadiusImpactKind) model.BlastRadiusImpactKind {
	if impactRank(upstream) < impactRank(edgeKind) {
		return upstream
	}
	return edgeKind
}

func impactRank(kind model.BlastRadiusImpactKind) int {
	switch kind {
	case model.BlastRadiusImpactRoot:
		return 4
	case model.BlastRadiusImpactHard:
		return 3
	case model.BlastRadiusImpactFailover:
		return 2
	case model.BlastRadiusImpactDegraded:
		return 1
	case model.BlastRadiusImpactRisk:
		return 0
	default:
		return -1
	}
}

func environmentTierRank(tier string) int {
	switch tier {
	case model.EnvironmentTierProduction:
		return 4
	case model.EnvironmentTierStaging:
		return 3
	case model.EnvironmentTierDevelopment:
		return 2
	case model.EnvironmentTierTest:
		return 1
	default:
		return 0
	}
}

func blastRadiusRelationOrder(rt model.RelationType) int {
	switch rt {
	case model.RelationTypeDependsOn:
		return 1
	case model.RelationTypeRunsOn:
		return 2
	case model.RelationTypePointsTo:
		return 3
	case model.RelationTypeFronts:
		return 4
	case model.RelationTypeMemberOf:
		return 5
	case model.RelationTypeReplicatesTo:
		return 6
	case model.RelationTypeManages:
		return 7
	default:
		return 8
	}
}

func sortBlastRadiusRelations(relations []model.ResourceRelation) {
	sort.Slice(relations, func(i, j int) bool {
		if blastRadiusRelationOrder(relations[i].RelationType) != blastRadiusRelationOrder(relations[j].RelationType) {
			return blastRadiusRelationOrder(relations[i].RelationType) < blastRadiusRelationOrder(relations[j].RelationType)
		}
		if relations[i].FromResourceID != relations[j].FromResourceID {
			return relations[i].FromResourceID < relations[j].FromResourceID
		}
		if relations[i].ToResourceID != relations[j].ToResourceID {
			return relations[i].ToResourceID < relations[j].ToResourceID
		}
		return relations[i].ID < relations[j].ID
	})
}
