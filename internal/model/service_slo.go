package model

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// Closed Service SLO SLI kinds (ADR-5).
const (
	SLIKindProbeAvailability    = "probe_availability"
	SLIKindIncidentAvailability = "incident_availability"
	SLIKindIncidentMTTR         = "incident_mttr"
	SLIKindChangeFailureRate    = "change_failure_rate"
)

// Closed incident severity filters for incident_* SLIs.
const (
	SLOSeverityFilterP1Only = "p1_only"
	SLOSeverityFilterP1P2   = "p1_p2"
	SLOSeverityFilterAll    = "all"
)

// Closed evaluation status enums.
const (
	SLODataStatusOK               = "ok"
	SLODataStatusInsufficientData = "insufficient_data"

	SLOBudgetStatusHealthy          = "healthy"
	SLOBudgetStatusWarning          = "warning"
	SLOBudgetStatusCritical         = "critical"
	SLOBudgetStatusExhausted        = "exhausted"
	SLOBudgetStatusInsufficientData = "insufficient_data"
)

const (
	MaxSLONameRunes          = 120
	MaxSLODescriptionRunes   = 500
	MaxSLOMTTRTargetSeconds  = 604800.0
	DefaultSLOFastBurnRate   = 14.40
	DefaultSLOSlowBurnRate   = 6.00
	MaxSLOBurnRateThreshold  = 100.0
	MaxSLOListPageSize       = 100
	DefaultSLOListPageSize   = 20
	MinIncidentAvailObsHours = time.Hour
)

// ServiceSLO is a persisted Service-Level Objective bound to an active service CI.
type ServiceSLO struct {
	ID                    uint64    `json:"id"`
	ResourceID            uint64    `json:"resourceId"`
	ResourceName          string    `json:"resourceName"`
	ResourceDisplayName   string    `json:"resourceDisplayName"`
	EnvironmentID         uint64    `json:"environmentId"`
	EnvironmentSlug       string    `json:"environmentSlug"`
	EnvironmentName       string    `json:"environmentName"`
	EnvironmentTier       string    `json:"environmentTier"`
	OwnerID               uint64    `json:"ownerId"`
	Name                  string    `json:"name"`
	Description           string    `json:"description"`
	SLIKind               string    `json:"sliKind"`
	TargetValue           float64   `json:"targetValue"`
	WindowDays            int       `json:"windowDays"`
	SeverityFilter        string    `json:"severityFilter"`
	BurnRateFastThreshold float64   `json:"burnRateFastThreshold"`
	BurnRateSlowThreshold float64   `json:"burnRateSlowThreshold"`
	IsActive              bool      `json:"isActive"`
	Version               uint64    `json:"version"`
	CreatedByUserID       uint64    `json:"createdByUserId"`
	UpdatedByUserID       uint64    `json:"updatedByUserId"`
	CreatedAt             time.Time `json:"createdAt"`
	UpdatedAt             time.Time `json:"updatedAt"`
}

// ServiceSLOEvaluation reports honest live SLI attainment, remaining error
// budget, and multi-window burn rates. Nullable pointers stay strictly null
// when denominators are zero or not applicable (ADR-4, ADR-5).
type ServiceSLOEvaluation struct {
	WindowStart            time.Time `json:"windowStart"`
	WindowEnd              time.Time `json:"windowEnd"`
	DataStatus             string    `json:"dataStatus"`
	BudgetStatus           string    `json:"budgetStatus"`
	TargetMet              *bool     `json:"targetMet"`
	ActualPercent          *float64  `json:"actualPercent"`
	ActualSeconds          *float64  `json:"actualSeconds"`
	P95Seconds             *float64  `json:"p95Seconds"`
	AttainmentPercent      *float64  `json:"attainmentPercent"`
	BudgetRemainingPercent *float64  `json:"budgetRemainingPercent"`
	BurnRate1h             *float64  `json:"burnRate1h"`
	BurnRate6h             *float64  `json:"burnRate6h"`
	BurnRateOverall        *float64  `json:"burnRateOverall"`
	GoodCount              int64     `json:"goodCount"`
	BadCount               int64     `json:"badCount"`
	TotalCount             int64     `json:"totalCount"`
	UnknownCount           int64     `json:"unknownCount"`
	DowntimeSeconds        *float64  `json:"downtimeSeconds"`
	ObservedWindowSeconds  *float64  `json:"observedWindowSeconds"`
}

// ServiceSLOWithEvaluation bundles a ServiceSLO definition with its live evaluation.
type ServiceSLOWithEvaluation struct {
	ServiceSLO
	Evaluation ServiceSLOEvaluation `json:"evaluation"`
}

// ServiceSLOListQuery filters GET /ops/slos.
type ServiceSLOListQuery struct {
	ResourceID    *uint64
	EnvironmentID *uint64
	SLIKind       string
	IsActive      *bool
	Page          int
	PageSize      int
}

// ServiceSLOListResponse is the paginated response for GET /ops/slos.
type ServiceSLOListResponse struct {
	Items    []ServiceSLOWithEvaluation `json:"items"`
	PageInfo PageInfo                   `json:"pageInfo"`
}

// ServiceSLOCreateRequest is the request payload for POST /ops/slos.
type ServiceSLOCreateRequest struct {
	ResourceID            uint64   `json:"resourceId"`
	Name                  string   `json:"name"`
	Description           string   `json:"description,omitempty"`
	SLIKind               string   `json:"sliKind"`
	TargetValue           float64  `json:"targetValue"`
	WindowDays            int      `json:"windowDays"`
	SeverityFilter        string   `json:"severityFilter,omitempty"`
	BurnRateFastThreshold *float64 `json:"burnRateFastThreshold,omitempty"`
	BurnRateSlowThreshold *float64 `json:"burnRateSlowThreshold,omitempty"`
	IsActive              *bool    `json:"isActive,omitempty"`
}

// ServiceSLOPatchRequest is the request payload for PATCH /ops/slos/{id}.
type ServiceSLOPatchRequest struct {
	Name                  *string  `json:"name,omitempty"`
	Description           *string  `json:"description,omitempty"`
	TargetValue           *float64 `json:"targetValue,omitempty"`
	SeverityFilter        *string  `json:"severityFilter,omitempty"`
	BurnRateFastThreshold *float64 `json:"burnRateFastThreshold,omitempty"`
	BurnRateSlowThreshold *float64 `json:"burnRateSlowThreshold,omitempty"`
	IsActive              *bool    `json:"isActive,omitempty"`
}

// ProbeBucketCounts holds aggregated counts from resource_health_probe_buckets.
type ProbeBucketCounts struct {
	Healthy  int64
	Warning  int64
	Critical int64
	Unknown  int64
}

// TimeInterval represents a half-open [Start, End) UTC interval.
type TimeInterval struct {
	Start time.Time
	End   time.Time
}

// ValidateSLIKind validates the closed SLI kind allowlist.
func ValidateSLIKind(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case SLIKindProbeAvailability:
		return SLIKindProbeAvailability, nil
	case SLIKindIncidentAvailability:
		return SLIKindIncidentAvailability, nil
	case SLIKindIncidentMTTR:
		return SLIKindIncidentMTTR, nil
	case SLIKindChangeFailureRate:
		return SLIKindChangeFailureRate, nil
	default:
		return "", fmt.Errorf("sliKind must be one of probe_availability, incident_availability, incident_mttr, or change_failure_rate")
	}
}

// ValidateSLOWindowDays validates the closed rolling window allowlist (7, 30, 90).
func ValidateSLOWindowDays(days int) error {
	switch days {
	case 7, 30, 90:
		return nil
	default:
		return fmt.Errorf("windowDays must be 7, 30, or 90")
	}
}

// ValidateSLOSeverityFilter validates and canonicalizes severityFilter.
// For non-incident SLI kinds, it always canonicalizes to p1_p2.
func ValidateSLOSeverityFilter(sliKind, raw string) (string, error) {
	if sliKind != SLIKindIncidentAvailability && sliKind != SLIKindIncidentMTTR {
		if strings.TrimSpace(raw) == "" {
			return SLOSeverityFilterP1P2, nil
		}
		if _, err := parseSLOSeverityFilter(raw); err != nil {
			return "", err
		}
		return SLOSeverityFilterP1P2, nil
	}
	if strings.TrimSpace(raw) == "" {
		return SLOSeverityFilterP1P2, nil
	}
	return parseSLOSeverityFilter(raw)
}

func parseSLOSeverityFilter(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case SLOSeverityFilterP1Only:
		return SLOSeverityFilterP1Only, nil
	case SLOSeverityFilterP1P2:
		return SLOSeverityFilterP1P2, nil
	case SLOSeverityFilterAll:
		return SLOSeverityFilterAll, nil
	default:
		return "", fmt.Errorf("severityFilter must be one of p1_only, p1_p2, or all")
	}
}

// ValidateSLOTargetValue enforces exact numeric bounds preventing zero-budget
// divide-by-zero on ratio SLIs (strictly 0 < target < 100) and bounded positive
// target seconds for incident_mttr (0 < target <= 604800).
func ValidateSLOTargetValue(sliKind string, val float64) (float64, error) {
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, fmt.Errorf("targetValue must be a finite number")
	}
	rounded := math.Round(val*10000) / 10000
	if sliKind == SLIKindIncidentMTTR {
		if rounded <= 0 || rounded > MaxSLOMTTRTargetSeconds {
			return 0, fmt.Errorf("targetValue for incident_mttr must be > 0 and <= 604800 seconds")
		}
		return rounded, nil
	}
	if rounded <= 0 || rounded >= 100 {
		return 0, fmt.Errorf("targetValue for %s must be strictly between 0 and 100", sliKind)
	}
	return rounded, nil
}

// ValidateSLOBurnThresholds validates fast and slow multi-window burn-rate thresholds.
func ValidateSLOBurnThresholds(fast, slow float64) (float64, float64, error) {
	if math.IsNaN(fast) || math.IsInf(fast, 0) || math.IsNaN(slow) || math.IsInf(slow, 0) {
		return 0, 0, fmt.Errorf("burn rate thresholds must be finite numbers")
	}
	fast = math.Round(fast*100) / 100
	slow = math.Round(slow*100) / 100
	if fast <= 0 || fast > MaxSLOBurnRateThreshold {
		return 0, 0, fmt.Errorf("burnRateFastThreshold must be > 0 and <= 100")
	}
	if slow <= 0 || slow > MaxSLOBurnRateThreshold {
		return 0, 0, fmt.Errorf("burnRateSlowThreshold must be > 0 and <= 100")
	}
	if fast < slow {
		return 0, 0, fmt.Errorf("burnRateFastThreshold must be >= burnRateSlowThreshold")
	}
	return fast, slow, nil
}

// EvaluateProbeAvailabilitySLO computes exact zero-fake probe_availability SLI,
// error budget remaining, and 1h/6h multi-window burn rates.
func EvaluateProbeAvailabilitySLO(
	slo ServiceSLO,
	winStart, winEnd time.Time,
	windowCounts, counts1h, counts6h ProbeBucketCounts,
) ServiceSLOEvaluation {
	good := windowCounts.Healthy
	bad := windowCounts.Warning + windowCounts.Critical
	denom := good + bad
	eval := ServiceSLOEvaluation{
		WindowStart:  winStart.UTC(),
		WindowEnd:    winEnd.UTC(),
		GoodCount:    good,
		BadCount:     bad,
		TotalCount:   denom,
		UnknownCount: windowCounts.Unknown,
	}
	if denom <= 0 {
		eval.DataStatus = SLODataStatusInsufficientData
		eval.BudgetStatus = SLOBudgetStatusInsufficientData
		return eval
	}
	allowedBad := 1.0 - (slo.TargetValue / 100.0)
	actualBad := float64(bad) / float64(denom)
	actualPct := round4((float64(good) / float64(denom)) * 100.0)
	overallBurn := round4(actualBad / allowedBad)
	budgetRem := round4((1.0 - (actualBad / allowedBad)) * 100.0)
	met := actualPct >= slo.TargetValue

	eval.DataStatus = SLODataStatusOK
	eval.TargetMet = &met
	eval.ActualPercent = &actualPct
	eval.BudgetRemainingPercent = &budgetRem
	eval.BurnRateOverall = &overallBurn

	if denom1h := counts1h.Healthy + counts1h.Warning + counts1h.Critical; denom1h > 0 {
		b1 := round4((float64(counts1h.Warning+counts1h.Critical) / float64(denom1h)) / allowedBad)
		eval.BurnRate1h = &b1
	}
	if denom6h := counts6h.Healthy + counts6h.Warning + counts6h.Critical; denom6h > 0 {
		b6 := round4((float64(counts6h.Warning+counts6h.Critical) / float64(denom6h)) / allowedBad)
		eval.BurnRate6h = &b6
	}
	eval.BudgetStatus = classifyRatioBudgetStatus(budgetRem, eval.BurnRate1h, eval.BurnRate6h, slo.BurnRateFastThreshold, slo.BurnRateSlowThreshold)
	return eval
}

// MergeTimeIntervals clamps intervals to [boundStart, boundEnd], sorts them,
// merges overlaps, and returns total covered seconds bounded in [0, boundEnd-boundStart].
func MergeTimeIntervals(intervals []TimeInterval, boundStart, boundEnd time.Time) float64 {
	if !boundEnd.After(boundStart) || len(intervals) == 0 {
		return 0
	}
	clamped := make([]TimeInterval, 0, len(intervals))
	for _, iv := range intervals {
		s := iv.Start.UTC()
		e := iv.End.UTC()
		if s.Before(boundStart) {
			s = boundStart
		}
		if e.After(boundEnd) {
			e = boundEnd
		}
		if e.After(s) {
			clamped = append(clamped, TimeInterval{Start: s, End: e})
		}
	}
	if len(clamped) == 0 {
		return 0
	}
	sort.Slice(clamped, func(i, j int) bool {
		if !clamped[i].Start.Equal(clamped[j].Start) {
			return clamped[i].Start.Before(clamped[j].Start)
		}
		return clamped[i].End.Before(clamped[j].End)
	})
	merged := clamped[0]
	var total float64
	for _, iv := range clamped[1:] {
		if !iv.Start.After(merged.End) {
			if iv.End.After(merged.End) {
				merged.End = iv.End
			}
		} else {
			total += merged.End.Sub(merged.Start).Seconds()
			merged = iv
		}
	}
	total += merged.End.Sub(merged.Start).Seconds()
	maxSecs := boundEnd.Sub(boundStart).Seconds()
	if total > maxSecs {
		total = maxSecs
	}
	if total < 0 {
		total = 0
	}
	return total
}

// EvaluateIncidentAvailabilitySLO computes incident-based availability over
// merged non-overlapping outage intervals clamped to max(winStart, resourceCreatedAt).
func EvaluateIncidentAvailabilitySLO(
	slo ServiceSLO,
	winStart, winEnd, resourceCreatedAt time.Time,
	intervals []TimeInterval,
) ServiceSLOEvaluation {
	effStart := winStart.UTC()
	if !resourceCreatedAt.IsZero() && resourceCreatedAt.UTC().After(effStart) {
		effStart = resourceCreatedAt.UTC()
	}
	winEndUTC := winEnd.UTC()
	obsSecs := winEndUTC.Sub(effStart).Seconds()
	eval := ServiceSLOEvaluation{
		WindowStart: winStart.UTC(),
		WindowEnd:   winEndUTC,
	}
	if obsSecs < MinIncidentAvailObsHours.Seconds() {
		eval.DataStatus = SLODataStatusInsufficientData
		eval.BudgetStatus = SLOBudgetStatusInsufficientData
		return eval
	}
	downtimeSecs := MergeTimeIntervals(intervals, effStart, winEndUTC)
	goodSecs := obsSecs - downtimeSecs
	if goodSecs < 0 {
		goodSecs = 0
	}
	allowedBad := 1.0 - (slo.TargetValue / 100.0)
	actualBad := downtimeSecs / obsSecs
	actualPct := round4((goodSecs / obsSecs) * 100.0)
	overallBurn := round4(actualBad / allowedBad)
	budgetRem := round4((1.0 - (actualBad / allowedBad)) * 100.0)
	met := actualPct >= slo.TargetValue
	dtRounded := round4(downtimeSecs)
	obsRounded := round4(obsSecs)

	eval.DataStatus = SLODataStatusOK
	eval.TargetMet = &met
	eval.ActualPercent = &actualPct
	eval.BudgetRemainingPercent = &budgetRem
	eval.BurnRateOverall = &overallBurn
	eval.DowntimeSeconds = &dtRounded
	eval.ObservedWindowSeconds = &obsRounded
	eval.GoodCount = int64(math.Round(goodSecs))
	eval.BadCount = int64(math.Round(downtimeSecs))
	eval.TotalCount = int64(math.Round(obsSecs))
	eval.BudgetStatus = classifyRatioBudgetStatus(budgetRem, nil, nil, slo.BurnRateFastThreshold, slo.BurnRateSlowThreshold)
	return eval
}

// EvaluateIncidentMTTRSLO computes median/P95 MTTR and within-target attainment
// percentage without fabricating fake burn rates (ADR-5).
func EvaluateIncidentMTTRSLO(
	slo ServiceSLO,
	winStart, winEnd time.Time,
	durationSamples []float64,
) ServiceSLOEvaluation {
	eval := ServiceSLOEvaluation{
		WindowStart: winStart.UTC(),
		WindowEnd:   winEnd.UTC(),
	}
	if len(durationSamples) == 0 {
		eval.DataStatus = SLODataStatusInsufficientData
		eval.BudgetStatus = SLOBudgetStatusInsufficientData
		return eval
	}
	var good int64
	for _, d := range durationSamples {
		if d <= slo.TargetValue {
			good++
		}
	}
	total := int64(len(durationSamples))
	bad := total - good
	median := ComputePercentileSeconds(durationSamples, 50)
	p95 := ComputePercentileSeconds(durationSamples, 95)
	attainment := round4((float64(good) / float64(total)) * 100.0)
	met := median != nil && *median <= slo.TargetValue

	eval.DataStatus = SLODataStatusOK
	eval.TargetMet = &met
	eval.ActualSeconds = median
	eval.P95Seconds = p95
	eval.AttainmentPercent = &attainment
	eval.GoodCount = good
	eval.BadCount = bad
	eval.TotalCount = total
	if !met {
		eval.BudgetStatus = SLOBudgetStatusExhausted
	} else if attainment < 80.0 {
		eval.BudgetStatus = SLOBudgetStatusWarning
	} else {
		eval.BudgetStatus = SLOBudgetStatusHealthy
	}
	return eval
}

// EvaluateChangeFailureRateSLO computes deduplicated change failure rate
// percentage (lower is better; targetValue is max allowed failure %).
func EvaluateChangeFailureRateSLO(
	slo ServiceSLO,
	winStart, winEnd time.Time,
	failedCount, terminalTotal int64,
) ServiceSLOEvaluation {
	good := terminalTotal - failedCount
	if good < 0 {
		good = 0
	}
	eval := ServiceSLOEvaluation{
		WindowStart: winStart.UTC(),
		WindowEnd:   winEnd.UTC(),
		GoodCount:   good,
		BadCount:    failedCount,
		TotalCount:  terminalTotal,
	}
	if terminalTotal <= 0 {
		eval.DataStatus = SLODataStatusInsufficientData
		eval.BudgetStatus = SLOBudgetStatusInsufficientData
		return eval
	}
	actualPct := round4((float64(failedCount) / float64(terminalTotal)) * 100.0)
	overallBurn := round4(actualPct / slo.TargetValue)
	budgetRem := round4((1.0 - (actualPct / slo.TargetValue)) * 100.0)
	met := actualPct <= slo.TargetValue

	eval.DataStatus = SLODataStatusOK
	eval.TargetMet = &met
	eval.ActualPercent = &actualPct
	eval.BudgetRemainingPercent = &budgetRem
	eval.BurnRateOverall = &overallBurn
	eval.BudgetStatus = classifyRatioBudgetStatus(budgetRem, nil, nil, slo.BurnRateFastThreshold, slo.BurnRateSlowThreshold)
	return eval
}

func classifyRatioBudgetStatus(budgetRemaining float64, burn1h, burn6h *float64, fastThresh, slowThresh float64) string {
	if budgetRemaining <= 0 {
		return SLOBudgetStatusExhausted
	}
	if (burn1h != nil && *burn1h >= fastThresh) || budgetRemaining < 25.0 {
		return SLOBudgetStatusCritical
	}
	if (burn6h != nil && *burn6h >= slowThresh) || budgetRemaining < 50.0 {
		return SLOBudgetStatusWarning
	}
	return SLOBudgetStatusHealthy
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}
