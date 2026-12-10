package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/fan/controlhub/internal/model"
)

var ErrDeploymentReceiptConflict = fmt.Errorf("%w: deployment event ID was recorded with different evidence", ErrResourceConflict)

const (
	deploymentWindow       = 24 * time.Hour
	dependencyDepth        = 2
	investigationLimit     = 20
	deploymentLimit        = 50
	serviceDependencyDepth = 1
)

const (
	dependencyCurrent = iota
	dependencyUnknown
	dependencyStale
)

var dependencyFreshness = [...]string{"current", "unknown", "stale"}

// DeploymentActor identifies the authenticated human administrator or
// administrator-issued release machine principal that recorded a receipt.
// Exactly one field must be non-zero.
type DeploymentActor struct {
	UserID             uint64
	MachinePrincipalID uint64
}

func (a DeploymentActor) Valid() bool {
	return (a.UserID != 0) != (a.MachinePrincipalID != 0)
}

type DeploymentRepository interface {
	RecordDeployment(context.Context, DeploymentActor, model.DeploymentReceipt, time.Time) (model.DeploymentReceipt, error)
	IsDeploymentEnvironment(context.Context, uint64) (bool, error)
	DeploymentServiceEvidence(context.Context, []uint64) (map[uint64]model.DeploymentServiceEvidence, error)
	ListDeployments(context.Context, uint64, []uint64, time.Time, time.Time, int) ([]model.DeploymentReceipt, error)
}

type DeploymentService struct {
	repo           DeploymentRepository
	topology       *TopologyService
	clock          Clock
	metrics        *InvestigationMetrics
	captureKey     []byte
	runs           InvestigationRunRepository
	executions     ExecutionEvidenceReader
	personalBudget PersonalQueryBudget
}

func NewDeploymentService(repo DeploymentRepository, topology *TopologyService, clock Clock) *DeploymentService {
	return &DeploymentService{repo: repo, topology: topology, clock: clock}
}

func (s *DeploymentService) WithPersonalQueryBudget(budget PersonalQueryBudget) *DeploymentService {
	s.personalBudget = budget
	return s
}

// ChargePersonalCall enforces the per-owner PersonalQueryBudget (1 call
// reserved, 0 business rows settled) for a personal-token investigation call.
// Fails closed with ErrQueryBackendFailure when no personal budget is wired.
func (s *DeploymentService) ChargePersonalCall(ctx context.Context, ownerID uint64, fn func(context.Context) error) error {
	if ownerID == 0 {
		return ErrMachineScopeDenied
	}
	if s.personalBudget == nil {
		return ErrQueryBackendFailure
	}
	reservation, err := s.personalBudget.Reserve(ctx, ownerID, 1)
	if err != nil {
		if errors.Is(err, ErrQueryRateLimited) || errors.Is(err, ErrQueryNotAllowed) {
			return err
		}
		return ErrQueryBackendFailure
	}
	runErr := fn(ctx)
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), evidencePersistenceWindow)
	defer cancel()
	if settleErr := s.personalBudget.Settle(settleCtx, ownerID, reservation, 0, 0); settleErr != nil {
		return ErrQueryBackendFailure
	}
	return runErr
}

func (s *DeploymentService) SetInvestigationMetrics(metrics *InvestigationMetrics) {
	s.metrics = metrics
}

// WithCaptureKey signs the evidence returned to an operator so a save stores
// exactly what was reviewed.
func (s *DeploymentService) WithCaptureKey(key []byte) *DeploymentService {
	s.captureKey = append([]byte(nil), key...)
	return s
}

func (s *DeploymentService) Record(ctx context.Context, actor DeploymentActor, receipt model.DeploymentReceipt) (model.DeploymentReceipt, error) {
	if !actor.Valid() {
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
		if node.Archived || node.Restricted {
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

// InvestigateService opens an investigation from one service's own deployment
// receipts. The window is fixed to the preceding 24 hours, so a selected
// receipt must be inside it and no other service's receipt can be selected.
func (s *DeploymentService) InvestigateService(ctx context.Context, serviceID uint64, eventID string) (model.ServiceInvestigation, error) {
	return s.investigateService(ctx, serviceID, eventID, nil)
}

func (s *DeploymentService) investigateService(ctx context.Context, serviceID uint64, eventID string, pinned *model.DeploymentReceipt) (model.ServiceInvestigation, error) {
	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	from := now.Add(-deploymentWindow)
	root, err := s.topology.repo.GetResourceContext(ctx, serviceID)
	if err != nil {
		return model.ServiceInvestigation{}, err
	}
	if root.ArchivedAt != nil || root.ResourceType != model.ResourceTypeService {
		return model.ServiceInvestigation{}, ErrResourceNotFound
	}
	allowed, err := s.repo.IsDeploymentEnvironment(ctx, root.EnvironmentID)
	if err != nil {
		return model.ServiceInvestigation{}, err
	}
	if !allowed {
		return model.ServiceInvestigation{}, ErrResourceNotFound
	}
	var receipts []model.DeploymentReceipt
	if pinned != nil {
		if pinned.ServiceID != serviceID || pinned.EnvironmentID != root.EnvironmentID {
			return model.ServiceInvestigation{}, ErrResourceNotFound
		}
		receipts = []model.DeploymentReceipt{*pinned}
	} else {
		receipts, err = s.repo.ListDeployments(ctx, root.EnvironmentID, []uint64{serviceID}, from, now, deploymentLimit+1)
		if err != nil {
			return model.ServiceInvestigation{}, err
		}
	}
	evidence, err := s.repo.DeploymentServiceEvidence(ctx, []uint64{serviceID})
	if err != nil {
		return model.ServiceInvestigation{}, err
	}
	out := model.ServiceInvestigation{
		Service:       model.InvestigationService{ServiceID: root.ID, Name: root.DisplayName, Owner: evidence[serviceID].Owner},
		EnvironmentID: root.EnvironmentID, WindowStart: from, WindowEnd: now,
		Deployments: []model.DeploymentReceipt{}, Dependencies: []model.InvestigationDependency{},
	}
	if catalog := evidence[serviceID].Catalog; catalog != nil {
		out.Service.DeclaredTeam = catalog.DeclaredTeam
	}
	if len(receipts) > deploymentLimit {
		out.DeploymentTruncated = true
		receipts = receipts[:deploymentLimit]
	}
	for _, receipt := range receipts {
		if receipt.ServiceID != serviceID || receipt.EnvironmentID != root.EnvironmentID {
			continue
		}
		out.Deployments = append(out.Deployments, receipt)
		if eventID != "" && receipt.EventID == eventID {
			selected := receipt
			out.Selected = &selected
		}
	}
	if eventID != "" && out.Selected == nil {
		return model.ServiceInvestigation{}, fmt.Errorf("%w: deployment receipt is not recorded for this service in the window", ErrValidationFailed)
	}
	graph, err := s.topology.BuildTopologyContext(ctx, model.TopologyQuery{
		RootID: serviceID, EnvironmentID: root.EnvironmentID, Depth: serviceDependencyDepth,
		Direction: model.TopologyDirectionDownstream, RelationType: model.RelationTypeDependsOn,
	})
	if err != nil {
		return model.ServiceInvestigation{}, err
	}
	out.TopologyTruncated = graph.Truncated
	for _, node := range graph.Nodes {
		if node.ID == serviceID || node.Archived || node.Restricted {
			continue
		}
		if len(out.Dependencies) == investigationLimit {
			out.TopologyTruncated = true
			break
		}
		freshness := dependencyUnknown
		for _, edge := range graph.Edges {
			if edge.FromResourceID == serviceID && edge.ToResourceID == node.ID {
				freshness = dependencyAge(edge, evidence[serviceID].Catalog, from, now)
			}
		}
		out.Dependencies = append(out.Dependencies, model.InvestigationDependency{
			ResourceID: node.ID, Name: node.DisplayName, Type: string(node.ResourceType),
			Freshness: dependencyFreshness[freshness],
		})
	}
	if out.Selected != nil {
		latency, errorRate := s.metrics.readAll(ctx, *out.Selected, now)
		out.Latency = &latency
		out.ErrorRate = &errorRate
	}
	if len(s.captureKey) > 0 && out.Selected != nil {
		digest, err := captureDigest(out)
		if err != nil {
			return model.ServiceInvestigation{}, err
		}
		token, err := s.signCapture(root.ID, out.Selected.EventID, digest, now)
		if err != nil {
			return model.ServiceInvestigation{}, err
		}
		out.CaptureToken = token
	}
	return out, nil
}

func dependencyAge(edge model.TopologyEdge, catalog *model.GitServiceCatalog, from, at time.Time) int {
	stamp := edge.RecordedAt
	if stamp.After(at) {
		return dependencyUnknown
	}
	if catalog != nil && (catalog.DatabaseResourceID == edge.ToResourceID || slices.Contains(catalog.DependencyResourceIDs, edge.ToResourceID)) {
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
