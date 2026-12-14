package metrics

import (
	"fmt"
	"strings"
	"sync/atomic"
)

// Closed low-cardinality label allowlists for v1.10.0 Schema Diff, Tightening-Only
// Disclosure Discovery, GitOps SQL Intake, Progressive SQL Rollouts, and Governed
// MCP Actions. Sorted lexicographically so /metrics renders deterministically with
// zero DB queries during scrapes.
var (
	v110SchemaDiffFamilies = []string{"mysql", "postgresql", "unknown"}
	v110SchemaDiffOutcomes = []string{"created_change", "denied", "error", "succeeded", "truncated"}

	v110DiscoveryEngines = []string{"mysql", "postgresql", "tidb", "unknown"}
	v110DiscoveryActions = []string{"applied", "error", "scanned"}

	v110GitOpsProviders = []string{"generic", "github_actions", "gitlab_ci"}
	v110GitOpsOutcomes  = []string{"conflict", "duplicate", "ingested", "rate_limited", "rejected", "unauthorized"}

	v110RolloutOutcomes = []string{"cancelled", "completed", "created", "failed", "paused", "resumed", "stage_executed"}

	v110MCPActions  = []string{"capabilities", "disclosure_explain", "query_access_request", "schema_diff", "sql_draft", "sql_lint", "sql_precheck"}
	v110MCPOutcomes = []string{"denied", "error", "rate_limited", "succeeded"}
)

type v110Metrics struct {
	schemaDiff map[pairKey]*atomic.Uint64
	discovery  map[pairKey]*atomic.Uint64
	gitops     map[pairKey]*atomic.Uint64
	rollouts   map[string]*atomic.Uint64
	mcpActions map[pairKey]*atomic.Uint64
}

func newV110Metrics() *v110Metrics {
	m := &v110Metrics{
		schemaDiff: make(map[pairKey]*atomic.Uint64, len(v110SchemaDiffFamilies)*len(v110SchemaDiffOutcomes)),
		discovery:  make(map[pairKey]*atomic.Uint64, len(v110DiscoveryEngines)*len(v110DiscoveryActions)),
		gitops:     make(map[pairKey]*atomic.Uint64, len(v110GitOpsProviders)*len(v110GitOpsOutcomes)),
		rollouts:   make(map[string]*atomic.Uint64, len(v110RolloutOutcomes)),
		mcpActions: make(map[pairKey]*atomic.Uint64, len(v110MCPActions)*len(v110MCPOutcomes)),
	}
	for _, fam := range v110SchemaDiffFamilies {
		for _, out := range v110SchemaDiffOutcomes {
			m.schemaDiff[pairKey{fam, out}] = &atomic.Uint64{}
		}
	}
	for _, eng := range v110DiscoveryEngines {
		for _, act := range v110DiscoveryActions {
			m.discovery[pairKey{eng, act}] = &atomic.Uint64{}
		}
	}
	for _, prov := range v110GitOpsProviders {
		for _, out := range v110GitOpsOutcomes {
			m.gitops[pairKey{prov, out}] = &atomic.Uint64{}
		}
	}
	for _, out := range v110RolloutOutcomes {
		m.rollouts[out] = &atomic.Uint64{}
	}
	for _, act := range v110MCPActions {
		for _, out := range v110MCPOutcomes {
			m.mcpActions[pairKey{act, out}] = &atomic.Uint64{}
		}
	}
	return m
}

// RecordSchemaDiff increments controlhub_schema_diff_total{engine_family,outcome}.
func (r *Registry) RecordSchemaDiff(engineFamily, outcome string) {
	if r == nil || r.v110 == nil {
		return
	}
	fam := normalizeSchemaDiffFamily(engineFamily)
	out := normalizeClosedEnum(outcome, v110SchemaDiffOutcomes, "error")
	if c := r.v110.schemaDiff[pairKey{fam, out}]; c != nil {
		c.Add(1)
	}
}

// RecordDisclosureDiscovery increments controlhub_disclosure_discovery_total{engine,action}.
func (r *Registry) RecordDisclosureDiscovery(engine, action string) {
	if r == nil || r.v110 == nil {
		return
	}
	eng := normalizeDiscoveryEngine(engine)
	act := normalizeClosedEnum(action, v110DiscoveryActions, "error")
	if c := r.v110.discovery[pairKey{eng, act}]; c != nil {
		c.Add(1)
	}
}

// RecordGitOpsWebhook increments controlhub_gitops_webhooks_total{provider,outcome}.
func (r *Registry) RecordGitOpsWebhook(provider, outcome string) {
	if r == nil || r.v110 == nil {
		return
	}
	prov := normalizeClosedEnum(provider, v110GitOpsProviders, "generic")
	out := normalizeClosedEnum(outcome, v110GitOpsOutcomes, "rejected")
	if c := r.v110.gitops[pairKey{prov, out}]; c != nil {
		c.Add(1)
	}
}

// RecordRolloutRun increments controlhub_rollout_runs_total{outcome}.
func (r *Registry) RecordRolloutRun(outcome string) {
	if r == nil || r.v110 == nil {
		return
	}
	out := normalizeClosedEnum(outcome, v110RolloutOutcomes, "")
	if out == "" {
		return
	}
	if c := r.v110.rollouts[out]; c != nil {
		c.Add(1)
	}
}

// RecordMCPGovernedAction increments controlhub_mcp_governed_actions_total{action,outcome}.
func (r *Registry) RecordMCPGovernedAction(action, outcome string) {
	if r == nil || r.v110 == nil {
		return
	}
	act := normalizeClosedEnum(action, v110MCPActions, "")
	if act == "" {
		return
	}
	out := normalizeClosedEnum(outcome, v110MCPOutcomes, "error")
	if c := r.v110.mcpActions[pairKey{act, out}]; c != nil {
		c.Add(1)
	}
}

func normalizeSchemaDiffFamily(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "mysql", "mariadb", "percona", "tidb":
		return "mysql"
	case "postgresql", "postgres", "pg":
		return "postgresql"
	default:
		return "unknown"
	}
}

func normalizeDiscoveryEngine(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "mysql", "mariadb", "percona":
		return "mysql"
	case "postgresql", "postgres", "pg":
		return "postgresql"
	case "tidb":
		return "tidb"
	default:
		return "unknown"
	}
}

func (m *v110Metrics) writePrometheus(b *strings.Builder) {
	if m == nil {
		return
	}

	fmt.Fprintf(b, "# HELP controlhub_schema_diff_total Total cross-target schema diff comparisons and draft creations by engine family and outcome.\n")
	fmt.Fprintf(b, "# TYPE controlhub_schema_diff_total counter\n")
	for _, fam := range v110SchemaDiffFamilies {
		for _, out := range v110SchemaDiffOutcomes {
			fmt.Fprintf(b, "controlhub_schema_diff_total{engine_family=%q,outcome=%q} %d\n", fam, out, m.schemaDiff[pairKey{fam, out}].Load())
		}
	}

	fmt.Fprintf(b, "# HELP controlhub_disclosure_discovery_total Total tightening-only sensitive column discovery scans and applies by engine and action.\n")
	fmt.Fprintf(b, "# TYPE controlhub_disclosure_discovery_total counter\n")
	for _, eng := range v110DiscoveryEngines {
		for _, act := range v110DiscoveryActions {
			fmt.Fprintf(b, "controlhub_disclosure_discovery_total{engine=%q,action=%q} %d\n", eng, act, m.discovery[pairKey{eng, act}].Load())
		}
	}

	fmt.Fprintf(b, "# HELP controlhub_gitops_webhooks_total Total GitOps SQL PR webhook deliveries by provider and outcome.\n")
	fmt.Fprintf(b, "# TYPE controlhub_gitops_webhooks_total counter\n")
	for _, prov := range v110GitOpsProviders {
		for _, out := range v110GitOpsOutcomes {
			fmt.Fprintf(b, "controlhub_gitops_webhooks_total{provider=%q,outcome=%q} %d\n", prov, out, m.gitops[pairKey{prov, out}].Load())
		}
	}

	fmt.Fprintf(b, "# HELP controlhub_rollout_runs_total Total progressive SQL rollout run lifecycle transitions by outcome.\n")
	fmt.Fprintf(b, "# TYPE controlhub_rollout_runs_total counter\n")
	for _, out := range v110RolloutOutcomes {
		fmt.Fprintf(b, "controlhub_rollout_runs_total{outcome=%q} %d\n", out, m.rollouts[out].Load())
	}

	fmt.Fprintf(b, "# HELP controlhub_mcp_governed_actions_total Total governed MCP personal-token calls by action and outcome.\n")
	fmt.Fprintf(b, "# TYPE controlhub_mcp_governed_actions_total counter\n")
	for _, act := range v110MCPActions {
		for _, out := range v110MCPOutcomes {
			fmt.Fprintf(b, "controlhub_mcp_governed_actions_total{action=%q,outcome=%q} %d\n", act, out, m.mcpActions[pairKey{act, out}].Load())
		}
	}
}
