package model

import "time"

// DBHealthDigestJobConfig is the closed non-secret config schema for
// db_health_digest HA scheduled jobs.
type DBHealthDigestJobConfig struct {
	LookbackHours int `json:"lookbackHours"`
	TopLimit      int `json:"topLimit"`
}

const (
	DefaultDBHealthDigestLookbackHours = 24
	MinDBHealthDigestLookbackHours     = 1
	MaxDBHealthDigestLookbackHours     = 168
	DefaultDBHealthDigestTopLimit      = 5
	MinDBHealthDigestTopLimit          = 1
	MaxDBHealthDigestTopLimit          = 10
)

// DBHealthDigestFleetHealth summarizes latest persisted diagnostic snapshot
// counts across visible enabled database diagnostic targets.
type DBHealthDigestFleetHealth struct {
	TotalTargets     int `json:"totalTargets"`
	HealthyCount     int `json:"healthyCount"`
	WarningCount     int `json:"warningCount"`
	CriticalCount    int `json:"criticalCount"`
	UnreachableCount int `json:"unreachableCount"`
	NoSnapshotCount  int `json:"noSnapshotCount"`
}

// DBHealthDigestDegradedTarget summarizes one degraded database diagnostic target.
type DBHealthDigestDegradedTarget struct {
	ResourceID       uint64     `json:"resourceId"`
	DisplayName      string     `json:"displayName"`
	Engine           string     `json:"engine"`
	EnvironmentName  string     `json:"environmentName,omitempty"`
	Status           string     `json:"status"`
	ReplicationLagMs *int64     `json:"replicationLagMs,omitempty"`
	BlockedSessions  *uint32    `json:"blockedSessions,omitempty"`
	MaxLockWaitMs    *uint64    `json:"maxLockWaitMs,omitempty"`
	DeadlockDelta    *uint32    `json:"deadlockDelta,omitempty"`
	PGXIDFreezePct   *float64   `json:"pgXidFreezeRatioPct,omitempty"`
	CapturedAt       *time.Time `json:"capturedAt,omitempty"`
}

// DBHealthDigestSlowQuery summarizes one recent normalized slow-query digest
// from persisted db_slow_query_snapshots (strictly zero raw SQL literals).
type DBHealthDigestSlowQuery struct {
	ResourceID     uint64    `json:"resourceId"`
	DisplayName    string    `json:"displayName"`
	Engine         string    `json:"engine"`
	SchemaName     string    `json:"schemaName"`
	Digest         string    `json:"digest"`
	DigestPreview  string    `json:"digestPreview,omitempty"`
	CountStar      uint64    `json:"countStar"`
	TotalLatencyMs float64   `json:"totalLatencyMs"`
	AvgLatencyMs   float64   `json:"avgLatencyMs"`
	MaxLatencyMs   float64   `json:"maxLatencyMs"`
	DeltaLatencyMs *float64  `json:"deltaTotalLatencyMs,omitempty"`
	FullScanCount  uint64    `json:"fullScanCount"`
	CapturedAt     time.Time `json:"capturedAt"`
}

// DBHealthDigestPendingApprovals summarizes pending governance approval counts
// visible within the caller's or scheduled job's AccessScope.
type DBHealthDigestPendingApprovals struct {
	PendingChanges             int `json:"pendingChanges"`
	PendingDataExports         int `json:"pendingDataExports"`
	PendingQueryAccessRequests int `json:"pendingQueryAccessRequests"`
	PendingDisclosureReveals   int `json:"pendingDisclosureReveals"`
	TotalPending               int `json:"totalPending"`
}

// DBHealthDigestSummary is the structured daily database health digest returned
// by GET /ops/db-health-digest/preview and delivered via db.health_digest outbox events.
type DBHealthDigestSummary struct {
	GeneratedAt        time.Time                      `json:"generatedAt"`
	LookbackHours      int                            `json:"lookbackHours"`
	FleetHealth        DBHealthDigestFleetHealth      `json:"fleetHealth"`
	TopDegradedTargets []DBHealthDigestDegradedTarget `json:"topDegradedTargets"`
	TopSlowQueries     []DBHealthDigestSlowQuery      `json:"topSlowQueries"`
	PendingApprovals   DBHealthDigestPendingApprovals `json:"pendingApprovals"`
	OpenIncidentsCount int                            `json:"openIncidentsCount"`
	MarkdownPreview    string                         `json:"markdownPreview"`
}
