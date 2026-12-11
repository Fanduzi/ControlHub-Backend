package model

import (
	"fmt"
	"strings"
	"time"
)

const (
	DiscoveryRunSourceK8s       = "k8s"
	DiscoveryRunSourceHost      = "host"
	DiscoveryRunSourceCloud     = "cloud"
	DiscoveryRunSourceCollector = "collector"
	DiscoveryRunSourceManual    = "manual"

	DiscoveryRunStatusCompleted = "completed"
	DiscoveryRunStatusPartial   = "partial"
	DiscoveryRunStatusFailed    = "failed"

	DefaultDiscoveryRunsPageSize = 20
	MaxDiscoveryRunsPageSize     = 100
)

// DiscoveryRun is the read-only audit projection of one confirmed collector or
// manual inventory discovery run returned by GET /ops/discovery-runs.
type DiscoveryRun struct {
	ID                  uint64    `json:"id"`
	BatchScanID         string    `json:"batchScanId"`
	Source              string    `json:"source"`
	PrincipalName       string    `json:"principalName"`
	MachinePrincipalID  *uint64   `json:"machinePrincipalId"`
	EnvironmentID       *uint64   `json:"environmentId"`
	EnvironmentName     *string   `json:"environmentName"`
	CollectorScanResult *string   `json:"collectorScanResult"`
	Status              string    `json:"status"`
	DiscoveredCount     int       `json:"discoveredCount"`
	CreatedCount        int       `json:"createdCount"`
	UpdatedCount        int       `json:"updatedCount"`
	OmittedCount        int       `json:"omittedCount"`
	SkippedCount        int       `json:"skippedCount"`
	StartedAt           time.Time `json:"startedAt"`
	CompletedAt         time.Time `json:"completedAt"`
}

// DiscoveryRunListQuery captures validated filters for GET /ops/discovery-runs.
type DiscoveryRunListQuery struct {
	Page          int
	PageSize      int
	Source        string
	EnvironmentID *uint64
	Status        string
}

// DiscoveryRunListResponse is the paginated response envelope for GET /ops/discovery-runs.
type DiscoveryRunListResponse struct {
	Items    []DiscoveryRun `json:"items"`
	PageInfo PageInfo       `json:"pageInfo"`
}

// ValidateDiscoveryRunSource canonicalizes and validates an optional source filter.
func ValidateDiscoveryRunSource(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", nil
	}
	switch s {
	case DiscoveryRunSourceK8s, DiscoveryRunSourceHost, DiscoveryRunSourceCloud, DiscoveryRunSourceCollector, DiscoveryRunSourceManual:
		return s, nil
	default:
		return "", fmt.Errorf("source must be one of k8s, host, cloud, collector, or manual")
	}
}

// ValidateDiscoveryRunStatus canonicalizes and validates an optional status filter.
func ValidateDiscoveryRunStatus(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", nil
	}
	switch s {
	case DiscoveryRunStatusCompleted, DiscoveryRunStatusPartial, DiscoveryRunStatusFailed:
		return s, nil
	default:
		return "", fmt.Errorf("status must be one of completed, partial, or failed")
	}
}
