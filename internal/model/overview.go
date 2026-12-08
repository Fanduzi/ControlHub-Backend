// Package model provides domain entities for the resource management system.
package model

// OverviewMetrics holds server-aggregated posture counts for the overview workspace.
type OverviewMetrics struct {
	Total    int `json:"total"`
	Critical int `json:"critical"`
	Warning  int `json:"warning"`
	Pending  int `json:"pending"`
}

// OverviewSummary aggregates overview posture counts, missing health observation
// guidance, actionable attention resources, and dictionary lookups in a single read.
type OverviewSummary struct {
	Metrics                     OverviewMetrics `json:"metrics"`
	HasMissingHealthObservation bool            `json:"hasMissingHealthObservation"`
	AttentionResources          []Resource      `json:"attentionResources"`
	Environments                []Environment   `json:"environments"`
	Owners                      []Owner         `json:"owners"`
}

// IsDatabaseClusterActionable reports whether a database cluster has abnormal
// member health or lifecycle counts in its operational rollup.
func IsDatabaseClusterActionable(summary *DatabaseOperationalSummary) bool {
	if summary == nil {
		return false
	}
	return summary.CriticalMemberCount > 0 ||
		summary.WarningMemberCount > 0 ||
		summary.StoppedMemberCount > 0 ||
		summary.DegradedMemberCount > 0
}

// IsActionableOverviewResource matches the overview attention queue predicate:
// critical/warning health, non-running lifecycle, or database cluster member signals.
func IsActionableOverviewResource(r Resource) bool {
	if r.HealthStatus == string(HealthStatusCritical) || r.HealthStatus == string(HealthStatusWarning) {
		return true
	}
	if r.LifecycleStatus != string(LifecycleStatusRunning) {
		return true
	}
	if r.ResourceType == ResourceTypeDatabaseCluster {
		return IsDatabaseClusterActionable(r.DatabaseOperationalSummary)
	}
	return false
}

// IsMissingCollectorHealthObservation reports whether a resource has unknown
// effective health outside provisioning/decommissioning lifecycle states.
func IsMissingCollectorHealthObservation(healthStatus, lifecycleStatus string) bool {
	return healthStatus == string(HealthStatusUnknown) &&
		lifecycleStatus != string(LifecycleStatusProvisioning) &&
		lifecycleStatus != string(LifecycleStatusDecommissioning)
}
