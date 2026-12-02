package service

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/fan/controlhub/internal/model"
)

var ErrDeploymentReceiptConflict = fmt.Errorf("%w: deployment event ID was recorded with different evidence", ErrResourceConflict)

const (
	deploymentWindow   = 24 * time.Hour
	dependencyDepth    = 2
	investigationLimit = 20
	deploymentLimit    = 50
)

const (
	dependencyCurrent = iota
	dependencyUnknown
	dependencyStale
)

var dependencyFreshness = [...]string{"current", "unknown", "stale"}

type DeploymentRepository interface {
	RecordDeployment(context.Context, uint64, model.DeploymentReceipt, time.Time) (model.DeploymentReceipt, error)
	IsDeploymentEnvironment(context.Context, uint64) (bool, error)
	DeploymentServiceEvidence(context.Context, []uint64) (map[uint64]model.DeploymentServiceEvidence, error)
	ListDeployments(context.Context, uint64, []uint64, time.Time, time.Time, int) ([]model.DeploymentReceipt, error)
}

type DeploymentService struct {
	repo     DeploymentRepository
	topology *TopologyService
	clock    Clock
}

func NewDeploymentService(repo DeploymentRepository, topology *TopologyService, clock Clock) *DeploymentService {
	return &DeploymentService{repo: repo, topology: topology, clock: clock}
}

func (s *DeploymentService) Record(ctx context.Context, actor uint64, receipt model.DeploymentReceipt) (model.DeploymentReceipt, error) {
	if actor == 0 {
		return model.DeploymentReceipt{}, ErrValidationFailed
	}
	now := s.clock.Now().UTC()
	receipt.DeployedAt = receipt.DeployedAt.UTC().Truncate(time.Microsecond)
	if err := receipt.Validate(now); err != nil {
		return model.DeploymentReceipt{}, fmt.Errorf("%w: %s", ErrValidationFailed, err)
	}
	return s.repo.RecordDeployment(ctx, actor, receipt, now.Truncate(time.Microsecond))
}

func (s *DeploymentService) Investigate(ctx context.Context, databaseID uint64, at time.Time) (model.DeploymentInvestigation, error) {
	now := s.clock.Now().UTC()
	if at.IsZero() {
		at = now
	}
	at = at.UTC().Truncate(time.Microsecond)
	if at.Year() < 1001 || at.Year() > 9999 || at.After(now) {
		return model.DeploymentInvestigation{}, fmt.Errorf("%w: invalid symptom time", ErrValidationFailed)
	}
	root, err := s.topology.repo.GetResourceContext(ctx, databaseID)
	if err != nil {
		return model.DeploymentInvestigation{}, err
	}
	if root.ArchivedAt != nil || (root.ResourceType != model.ResourceTypeDatabaseInstance && root.ResourceType != model.ResourceTypeDatabaseCluster) {
		return model.DeploymentInvestigation{}, ErrResourceNotFound
	}
	allowed, err := s.repo.IsDeploymentEnvironment(ctx, root.EnvironmentID)
	if err != nil {
		return model.DeploymentInvestigation{}, err
	}
	if !allowed {
		return model.DeploymentInvestigation{}, ErrResourceNotFound
	}
	graph, err := s.topology.BuildTopologyContext(ctx, model.TopologyQuery{
		RootID: databaseID, EnvironmentID: root.EnvironmentID, Depth: dependencyDepth,
		Direction: model.TopologyDirectionUpstream, RelationType: model.RelationTypeDependsOn,
	})
	if err != nil {
		return model.DeploymentInvestigation{}, err
	}
	nodes := make(map[uint64]model.TopologyNode, len(graph.Nodes))
	var candidates []uint64
	for _, node := range graph.Nodes {
		if node.Archived {
			continue
		}
		nodes[node.ID] = node
		if node.ResourceType == model.ResourceTypeService {
			candidates = append(candidates, node.ID)
		}
	}
	evidence, err := s.repo.DeploymentServiceEvidence(ctx, candidates)
	if err != nil {
		return model.DeploymentInvestigation{}, err
	}
	paths := map[uint64]int{databaseID: dependencyCurrent}
	from := at.Add(-deploymentWindow)
	for hop := 1; hop <= dependencyDepth; hop++ {
		for _, edge := range graph.Edges {
			upstream, exists := nodes[edge.FromResourceID]
			downstream, reachable := paths[edge.ToResourceID]
			if !exists || !reachable || upstream.Distance != hop || nodes[edge.ToResourceID].Distance != hop-1 {
				continue
			}
			paths[upstream.ID] = max(paths[upstream.ID], downstream, dependencyAge(edge, evidence[upstream.ID].Catalog, from, at))
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, b := nodes[candidates[i]], nodes[candidates[j]]
		if a.Distance != b.Distance {
			return a.Distance < b.Distance
		}
		return a.ID < b.ID
	})
	out := model.DeploymentInvestigation{
		SymptomAt: at, WindowStart: from, EnvironmentID: root.EnvironmentID,
		TopologyTruncated: graph.Truncated, Services: []model.DeploymentDependency{},
	}
	ids := make([]uint64, 0, investigationLimit)
	byService := make(map[uint64]int, investigationLimit)
	for _, id := range candidates {
		rank, reachable := paths[id]
		if !reachable {
			continue
		}
		if len(ids) == investigationLimit {
			out.TopologyTruncated = true
			break
		}
		item := model.DeploymentDependency{
			ServiceID: id, Name: nodes[id].DisplayName, Owner: evidence[id].Owner,
			Freshness: dependencyFreshness[rank], Deployments: []model.DeploymentReceipt{},
		}
		if catalog := evidence[id].Catalog; catalog != nil {
			item.DeclaredTeam = catalog.DeclaredTeam
		}
		byService[id] = len(out.Services)
		ids = append(ids, id)
		out.Services = append(out.Services, item)
	}
	deployments, err := s.repo.ListDeployments(ctx, out.EnvironmentID, ids, from, at, deploymentLimit+1)
	if err != nil {
		return model.DeploymentInvestigation{}, err
	}
	if len(deployments) > deploymentLimit {
		out.DeploymentTruncated = true
		deployments = deployments[:deploymentLimit]
	}
	for _, deployment := range deployments {
		index := byService[deployment.ServiceID]
		out.Services[index].Deployments = append(out.Services[index].Deployments, deployment)
	}
	return out, nil
}

func dependencyAge(edge model.TopologyEdge, catalog *model.GitServiceCatalog, from, at time.Time) int {
	stamp := edge.RecordedAt
	if stamp.After(at) {
		return dependencyUnknown
	}
	if catalog != nil && catalog.DatabaseResourceID == edge.ToResourceID {
		if catalog.LastSuccessAt.After(at) || catalog.LastAttemptAt.After(at) || (catalog.MissingSince != nil && catalog.MissingSince.After(at)) {
			return dependencyUnknown
		}
		if catalog.MissingSince != nil || catalog.LastAttemptResult != model.CollectorScanResultComplete {
			return dependencyStale
		}
		stamp = catalog.LastSuccessAt
	}
	if stamp.IsZero() {
		return dependencyUnknown
	}
	if stamp.Before(from) {
		return dependencyStale
	}
	return dependencyCurrent
}
