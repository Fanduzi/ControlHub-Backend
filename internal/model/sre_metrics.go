package model

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

const (
	SREWindow7d  = "7d"
	SREWindow30d = "30d"
	SREWindow90d = "90d"
)

// ParseSREWindow validates the closed window allowlist ({7d, 30d, 90d},
// defaulting empty to 30d) and returns the canonical window label and day count.
func ParseSREWindow(raw string) (string, int, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return SREWindow30d, 30, nil
	}
	switch trimmed {
	case SREWindow7d:
		return SREWindow7d, 7, nil
	case SREWindow30d:
		return SREWindow30d, 30, nil
	case SREWindow90d:
		return SREWindow90d, 90, nil
	default:
		return "", 0, fmt.Errorf("window must be one of 7d, 30d, or 90d")
	}
}

// SREMetricsQuery holds validated query parameters for GET /ops/metrics/sre
// and GET /ops/metrics/sre/trends.
type SREMetricsQuery struct {
	Window        string
	WindowDays    int
	TeamID        *uint64
	EnvironmentID *uint64
	Tier          string
}

// SREIncidentSeverityBreakdown counts incidents in the window by severity.
type SREIncidentSeverityBreakdown struct {
	P1 int `json:"p1"`
	P2 int `json:"p2"`
	P3 int `json:"p3"`
	P4 int `json:"p4"`
}

// SREIncidentMetrics summarizes incident volume, latency percentiles, and
// postmortem completion for the caller's visible scope.
type SREIncidentMetrics struct {
	Total                        int                          `json:"total"`
	Open                         int                          `json:"open"`
	Resolved                     int                          `json:"resolved"`
	BySeverity                   SREIncidentSeverityBreakdown `json:"bySeverity"`
	MTTAMedianSeconds            *float64                     `json:"mttaMedianSeconds"`
	MTTAP95Seconds               *float64                     `json:"mttaP95Seconds"`
	MTTRMedianSeconds            *float64                     `json:"mttrMedianSeconds"`
	MTTRP95Seconds               *float64                     `json:"mttrP95Seconds"`
	P1P2PostmortemCompletionRate *float64                     `json:"p1p2PostmortemCompletionRate"`
}

// SREChangeMetrics summarizes governed change execution, deployments, failure
// rate, and active governance windows for the caller's visible scope.
type SREChangeMetrics struct {
	Total                    int      `json:"total"`
	Completed                int      `json:"completed"`
	FailedOrRolledBack       int      `json:"failedOrRolledBack"`
	DeploymentsTotal         int      `json:"deploymentsTotal"`
	ChangeFailureRate        *float64 `json:"changeFailureRate"`
	ActiveChangeFreezes      int      `json:"activeChangeFreezes"`
	ActiveMaintenanceWindows int      `json:"activeMaintenanceWindows"`
}

// SRERunbookMetrics summarizes governed runbook execution outcomes in window.
type SRERunbookMetrics struct {
	ExecutionsTotal int      `json:"executionsTotal"`
	Succeeded       int      `json:"succeeded"`
	Failed          int      `json:"failed"`
	SuccessRate     *float64 `json:"successRate"`
}

// SREFleetHealthBreakdown summarizes active CMDB CI health states.
type SREFleetHealthBreakdown struct {
	Healthy  int `json:"healthy"`
	Warning  int `json:"warning"`
	Critical int `json:"critical"`
	Unknown  int `json:"unknown"`
}

// SREFleetMetrics summarizes visible active CMDB inventory posture.
type SREFleetMetrics struct {
	ActiveResourcesTotal int                     `json:"activeResourcesTotal"`
	CICompletenessRate   *float64                `json:"ciCompletenessRate"`
	HealthBreakdown      SREFleetHealthBreakdown `json:"healthBreakdown"`
	ProbeConfiguredCount int                     `json:"probeConfiguredCount"`
}

// SREMetricsResponse is the payload returned by GET /ops/metrics/sre.
type SREMetricsResponse struct {
	Window          string             `json:"window"`
	From            time.Time          `json:"from"`
	To              time.Time          `json:"to"`
	ScopeRestricted bool               `json:"scopeRestricted"`
	Incidents       SREIncidentMetrics `json:"incidents"`
	Changes         SREChangeMetrics   `json:"changes"`
	Runbooks        SRERunbookMetrics  `json:"runbooks"`
	Fleet           SREFleetMetrics    `json:"fleet"`
}

// SRETrendPoint is one strictly UTC calendar-day bucket in GET /ops/metrics/sre/trends.
type SRETrendPoint struct {
	Date              string   `json:"date"`
	IncidentsOpened   int      `json:"incidentsOpened"`
	IncidentsResolved int      `json:"incidentsResolved"`
	MTTRMedianSeconds *float64 `json:"mttrMedianSeconds"`
	ChangesCompleted  int      `json:"changesCompleted"`
	ChangesFailed     int      `json:"changesFailed"`
	DeploymentsCount  int      `json:"deploymentsCount"`
	RunbookExecutions int      `json:"runbookExecutions"`
}

// SRETrendsResponse is the payload returned by GET /ops/metrics/sre/trends.
type SRETrendsResponse struct {
	Window string          `json:"window"`
	From   time.Time       `json:"from"`
	To     time.Time       `json:"to"`
	Points []SRETrendPoint `json:"points"`
}

// ComputePercentileSeconds computes the p-th percentile (p in [0, 100]) using
// standard linear interpolation over sorted samples, returning nil when empty.
func ComputePercentileSeconds(samples []float64, p float64) *float64 {
	if len(samples) == 0 {
		return nil
	}
	cp := append([]float64(nil), samples...)
	slices.Sort(cp)
	if len(cp) == 1 || p <= 0 {
		v := round2(cp[0])
		return &v
	}
	if p >= 100 {
		v := round2(cp[len(cp)-1])
		return &v
	}
	rank := (p / 100.0) * float64(len(cp)-1)
	lower := int(math.Floor(rank))
	upper := int(math.Ceil(rank))
	if lower == upper {
		v := round2(cp[lower])
		return &v
	}
	frac := rank - float64(lower)
	v := round2(cp[lower] + frac*(cp[upper]-cp[lower]))
	return &v
}

// ComputeRatioPtr returns numerator / denominator rounded to 4 decimals, or nil
// when denominator <= 0 (zero-denominator contract: null, never 0).
func ComputeRatioPtr(numerator, denominator int) *float64 {
	if denominator <= 0 {
		return nil
	}
	v := math.Round((float64(numerator)/float64(denominator))*10000) / 10000
	return &v
}

// ZeroFillSRETrendDays builds a dense slice of UTC YYYY-MM-DD dates covering
// every calendar day from from.UTC() through to.UTC() inclusive.
func ZeroFillSRETrendDays(from, to time.Time) []SRETrendPoint {
	startDay := time.Date(from.UTC().Year(), from.UTC().Month(), from.UTC().Day(), 0, 0, 0, 0, time.UTC)
	endDay := time.Date(to.UTC().Year(), to.UTC().Month(), to.UTC().Day(), 0, 0, 0, 0, time.UTC)
	if endDay.Before(startDay) {
		return []SRETrendPoint{}
	}
	days := int(endDay.Sub(startDay)/(24*time.Hour)) + 1
	points := make([]SRETrendPoint, 0, days)
	for cur := startDay; !cur.After(endDay); cur = cur.AddDate(0, 0, 1) {
		points = append(points, SRETrendPoint{
			Date: cur.Format("2006-01-02"),
		})
	}
	return points
}

func round2(v float64) float64 {
	if v < 0 {
		v = 0
	}
	return math.Round(v*100) / 100
}
