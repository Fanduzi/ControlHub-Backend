package model

import "time"

// BlastRadiusImpactKind classifies the severity of impact propagated to a node or edge.
type BlastRadiusImpactKind string

const (
	BlastRadiusImpactRoot     BlastRadiusImpactKind = "root"
	BlastRadiusImpactHard     BlastRadiusImpactKind = "hard"
	BlastRadiusImpactFailover BlastRadiusImpactKind = "failover"
	BlastRadiusImpactDegraded BlastRadiusImpactKind = "degraded"
	BlastRadiusImpactRisk     BlastRadiusImpactKind = "risk"
)

// BlastRadiusEdgeProvenance identifies how a dependency edge was established.
type BlastRadiusEdgeProvenance string

const (
	BlastRadiusProvenanceManual         BlastRadiusEdgeProvenance = "manual"
	BlastRadiusProvenanceGitCatalogSync BlastRadiusEdgeProvenance = "git_catalog_sync"
)

// BlastRadiusNode represents one root or impacted CI in a blast-radius graph.
// Restricted boundary stubs expose ONLY id, resourceType, hop, impactKind, and
// restricted=true (never name, environment, tier, team, or owner, [W2-P0-7]).
type BlastRadiusNode struct {
	ID              uint64                `json:"id"`
	ResourceType    ResourceType          `json:"resourceType"`
	Hop             int                   `json:"hop"`
	ImpactKind      BlastRadiusImpactKind `json:"impactKind"`
	Restricted      bool                  `json:"restricted,omitempty"`
	ResourceSubtype string                `json:"resourceSubtype,omitempty"`
	Name            string                `json:"name,omitempty"`
	DisplayName     string                `json:"displayName,omitempty"`
	EnvironmentID   uint64                `json:"environmentId,omitempty"`
	EnvironmentSlug string                `json:"environmentSlug,omitempty"`
	EnvironmentTier string                `json:"environmentTier,omitempty"`
	OwnerID         uint64                `json:"ownerId,omitempty"`
	HealthStatus    string                `json:"healthStatus,omitempty"`
	LifecycleStatus string                `json:"lifecycleStatus,omitempty"`
}

// BlastRadiusEdge represents one directed impact edge with provenance and freshness.
type BlastRadiusEdge struct {
	ID                   uint64                    `json:"id"`
	FromResourceID       uint64                    `json:"fromResourceId"`
	ToResourceID         uint64                    `json:"toResourceId"`
	RelationType         RelationType              `json:"relationType"`
	ImpactKind           BlastRadiusImpactKind     `json:"impactKind"`
	Provenance           BlastRadiusEdgeProvenance `json:"provenance"`
	RecordedAt           time.Time                 `json:"recordedAt"`
	DependencyAgeSeconds int64                     `json:"dependencyAgeSeconds"`
}

// BlastRadiusImpactedService summarizes one visible impacted service CI.
type BlastRadiusImpactedService struct {
	ID              uint64                `json:"id"`
	Name            string                `json:"name"`
	DisplayName     string                `json:"displayName"`
	EnvironmentID   uint64                `json:"environmentId"`
	EnvironmentSlug string                `json:"environmentSlug,omitempty"`
	EnvironmentTier string                `json:"environmentTier,omitempty"`
	Hop             int                   `json:"hop"`
	ImpactKind      BlastRadiusImpactKind `json:"impactKind"`
	// OwningTeamID is internal-only server provenance linking a visible service
	// to its verified owning team when one exists (never serialized on wire).
	OwningTeamID *uint64 `json:"-"`
}

// BlastRadiusImpactedTeam summarizes one team owning visible impacted CIs.
type BlastRadiusImpactedTeam struct {
	ID   uint64 `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// BlastRadiusResponse is returned by GET /resources/{id}/blast-radius.
// ImpactedServices, ImpactedTeams, and HighestTier are computed STRICTLY from
// visible nodes. RestrictedImpactedCount is a lower bound because BFS halts at
// out-of-scope boundaries ([W2-P0-7]).
type BlastRadiusResponse struct {
	RootResourceID          uint64                       `json:"rootResourceId"`
	Depth                   int                          `json:"depth"`
	HighestTier             *string                      `json:"highestTier"`
	ImpactedServices        []BlastRadiusImpactedService `json:"impactedServices"`
	ImpactedTeams           []BlastRadiusImpactedTeam    `json:"impactedTeams"`
	RestrictedImpactedCount int                          `json:"restrictedImpactedCount"`
	ScopeTruncated          bool                         `json:"scopeTruncated"`
	Truncated               bool                         `json:"truncated"`
	Nodes                   []BlastRadiusNode            `json:"nodes"`
	Edges                   []BlastRadiusEdge            `json:"edges"`
}
