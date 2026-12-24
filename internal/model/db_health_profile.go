package model

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// Closed scoring policy scope keys (precedence: engine:<engine> -> tier:<tier> -> default -> built-in).
const (
	DBHealthPolicyScopeDefault          = "default"
	DBHealthPolicyScopeTierProduction   = "tier:production"
	DBHealthPolicyScopeTierStaging      = "tier:staging"
	DBHealthPolicyScopeTierDevelopment  = "tier:development"
	DBHealthPolicyScopeTierTest         = "tier:test"
	DBHealthPolicyScopeEngineMySQL      = "engine:mysql"
	DBHealthPolicyScopeEngineTiDB       = "engine:tidb"
	DBHealthPolicyScopeEnginePostgreSQL = "engine:postgresql"
)

// Closed health profile grades.
const (
	DBHealthGradeA       = "A"
	DBHealthGradeB       = "B"
	DBHealthGradeC       = "C"
	DBHealthGradeD       = "D"
	DBHealthGradeF       = "F"
	DBHealthGradeUnknown = "unknown"
)

// Closed health profile capability statuses (aligns with DBWorkloadCapabilityStatus).
const (
	DBHealthCapAvailable        = "available"
	DBHealthCapPartial          = "partial"
	DBHealthCapUnavailable      = "unavailable"
	DBHealthCapPermissionDenied = "permission_denied"
	DBHealthCapUnconfigured     = "unconfigured"
	DBHealthCapDrift            = "drift"
	DBHealthCapUnsupported      = "unsupported"
)

// Closed health profile dimension keys.
const (
	DBHealthDimSchemaDesign     = "schema_design"
	DBHealthDimIndexHygiene     = "index_hygiene"
	DBHealthDimStorageBloat     = "storage_bloat"
	DBHealthDimCapacityRunway   = "capacity_runway"
	DBHealthDimRuntimeStability = "runtime_stability"
)

// Closed health check statuses.
const (
	DBHealthCheckAvailable        = "available"
	DBHealthCheckPartial          = "partial"
	DBHealthCheckUnavailable      = "unavailable"
	DBHealthCheckPermissionDenied = "permission_denied"
	DBHealthCheckUnsupported      = "unsupported"
)

// Closed health profile finding codes.
const (
	DBHealthFindingMissingPrimaryKey       = "missing_primary_key"
	DBHealthFindingLargeTable              = "large_table"
	DBHealthFindingTableBloatFragmentation = "table_bloat_fragmentation"
	DBHealthFindingUnusedIndex             = "unused_index"
	DBHealthFindingRedundantIndex          = "redundant_index"
	DBHealthFindingAutoIncSaturation       = "auto_increment_saturation"
	DBHealthFindingPGXIDWraparound         = "pg_xid_wraparound"
	DBHealthFindingTiDBStaleStats          = "tidb_stale_stats"
	DBHealthFindingTiDBMVCCOrRegionSkew    = "tidb_mvcc_or_region_skew"
	DBHealthFindingCapacityRunwayRisk      = "capacity_runway_risk"
	DBHealthFindingRuntimeInstability      = "replication_or_lock_instability"
)

// Closed finding severities.
const (
	DBHealthSeverityCritical = "critical"
	DBHealthSeverityWarning  = "warning"
	DBHealthSeverityInfo     = "info"
)

// Closed actionHint kinds.
const (
	DBHealthActionDraftIndexChange     = "draft_index_change"
	DBHealthActionDraftDDLChange       = "draft_ddl_change"
	DBHealthActionOpenPGAdvisor        = "open_pg_advisor"
	DBHealthActionInspectWorkload      = "inspect_workload"
	DBHealthActionInspectLifecycle     = "inspect_lifecycle"
	DBHealthActionPlanArchiveOrCleanup = "plan_archive_or_cleanup"
)

// Closed hot/cold workload table tiers.
const (
	DBHealthTableTierHot  = "hot"
	DBHealthTableTierWarm = "warm"
	DBHealthTableTierCold = "cold"
)

// Audit event names for scoring policy governance.
const (
	AuditEventDBHealthPolicyUpdated = "db_health_scoring_policy.updated"
	AuditEventDBHealthPolicyDeleted = "db_health_scoring_policy.deleted"
)

// DBHealthScoringWeights holds the integer weights (summing to 100) across the
// five database health dimensions.
type DBHealthScoringWeights struct {
	SchemaDesign     int `json:"schemaDesign"`
	IndexHygiene     int `json:"indexHygiene"`
	StorageBloat     int `json:"storageBloat"`
	CapacityRunway   int `json:"capacityRunway"`
	RuntimeStability int `json:"runtimeStability"`
}

// DBHealthScoringThresholds holds admin-configurable thresholds for findings
// and capacity runway alerts.
type DBHealthScoringThresholds struct {
	LargeTableGiB     float64 `json:"largeTableGib"`
	BloatPctWarn      float64 `json:"bloatPctWarn"`
	BloatPctCrit      float64 `json:"bloatPctCrit"`
	AutoIncPctWarn    float64 `json:"autoIncPctWarn"`
	AutoIncPctCrit    float64 `json:"autoIncPctCrit"`
	UnusedIndexMinMiB float64 `json:"unusedIndexMinMib"`
	CapacityTargetGiB float64 `json:"capacityTargetGib"`
	RunwayDaysWarn    int     `json:"runwayDaysWarn"`
	RunwayDaysCrit    int     `json:"runwayDaysCrit"`
}

// DefaultDBHealthScoringWeights returns the built-in equal-weighted defaults (sum = 100).
func DefaultDBHealthScoringWeights() DBHealthScoringWeights {
	return DBHealthScoringWeights{
		SchemaDesign:     20,
		IndexHygiene:     20,
		StorageBloat:     20,
		CapacityRunway:   20,
		RuntimeStability: 20,
	}
}

// DefaultDBHealthScoringThresholds returns the built-in default scoring thresholds.
func DefaultDBHealthScoringThresholds() DBHealthScoringThresholds {
	return DBHealthScoringThresholds{
		LargeTableGiB:     50,
		BloatPctWarn:      20,
		BloatPctCrit:      40,
		AutoIncPctWarn:    70,
		AutoIncPctCrit:    85,
		UnusedIndexMinMiB: 10,
		CapacityTargetGiB: 100,
		RunwayDaysWarn:    60,
		RunwayDaysCrit:    14,
	}
}

// ValidateDBHealthPolicyScopeKey validates and normalizes a scoring policy scope key.
func ValidateDBHealthPolicyScopeKey(raw string) (string, error) {
	k := strings.TrimSpace(raw)
	switch k {
	case DBHealthPolicyScopeDefault,
		DBHealthPolicyScopeTierProduction,
		DBHealthPolicyScopeTierStaging,
		DBHealthPolicyScopeTierDevelopment,
		DBHealthPolicyScopeTierTest,
		DBHealthPolicyScopeEngineMySQL,
		DBHealthPolicyScopeEngineTiDB,
		DBHealthPolicyScopeEnginePostgreSQL:
		return k, nil
	default:
		return "", fmt.Errorf("scopeKey must be one of default, tier:production, tier:staging, tier:development, tier:test, engine:mysql, engine:tidb, or engine:postgresql")
	}
}

// ValidateDBHealthGrade validates a health grade filter value.
func ValidateDBHealthGrade(raw string) (string, error) {
	g := strings.TrimSpace(raw)
	switch g {
	case DBHealthGradeA, DBHealthGradeB, DBHealthGradeC, DBHealthGradeD, DBHealthGradeF, DBHealthGradeUnknown:
		return g, nil
	default:
		return "", fmt.Errorf("grade must be one of A, B, C, D, F, or unknown")
	}
}

// GradeForHealthScore deterministically maps a nullable 0..100 score to a closed grade.
func GradeForHealthScore(score *int) string {
	if score == nil {
		return DBHealthGradeUnknown
	}
	v := *score
	switch {
	case v >= 90:
		return DBHealthGradeA
	case v >= 80:
		return DBHealthGradeB
	case v >= 70:
		return DBHealthGradeC
	case v >= 60:
		return DBHealthGradeD
	default:
		return DBHealthGradeF
	}
}

// Validate validates weights (each integer in 0..100 and summing strictly to 100).
func (w DBHealthScoringWeights) Validate() error {
	for _, field := range []struct {
		name string
		val  int
	}{
		{"schemaDesign", w.SchemaDesign},
		{"indexHygiene", w.IndexHygiene},
		{"storageBloat", w.StorageBloat},
		{"capacityRunway", w.CapacityRunway},
		{"runtimeStability", w.RuntimeStability},
	} {
		if field.val < 0 || field.val > 100 {
			return fmt.Errorf("weights.%s must be an integer between 0 and 100", field.name)
		}
	}
	sum := w.SchemaDesign + w.IndexHygiene + w.StorageBloat + w.CapacityRunway + w.RuntimeStability
	if sum != 100 {
		return fmt.Errorf("scoring weights must sum to 100 (got %d)", sum)
	}
	return nil
}

func isFinitePositive(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0
}

func isFiniteNonNeg(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

// Validate validates threshold bounds and warn/crit ordering.
func (t DBHealthScoringThresholds) Validate() error {
	if !isFinitePositive(t.LargeTableGiB) || t.LargeTableGiB > 1000000 {
		return errors.New("largeTableGib must be between 0 (exclusive) and 1000000")
	}
	if !isFinitePositive(t.BloatPctWarn) || t.BloatPctWarn >= 100 {
		return errors.New("bloatPctWarn must be in (0, 100)")
	}
	if !isFinitePositive(t.BloatPctCrit) || t.BloatPctCrit > 100 || t.BloatPctCrit <= t.BloatPctWarn {
		return errors.New("bloatPctCrit must be greater than bloatPctWarn and at most 100")
	}
	if !isFinitePositive(t.AutoIncPctWarn) || t.AutoIncPctWarn >= 100 {
		return errors.New("autoIncPctWarn must be in (0, 100)")
	}
	if !isFinitePositive(t.AutoIncPctCrit) || t.AutoIncPctCrit > 100 || t.AutoIncPctCrit <= t.AutoIncPctWarn {
		return errors.New("autoIncPctCrit must be greater than autoIncPctWarn and at most 100")
	}
	if !isFiniteNonNeg(t.UnusedIndexMinMiB) || t.UnusedIndexMinMiB > 1048576 {
		return errors.New("unusedIndexMinMib must be between 0 and 1048576")
	}
	if !isFinitePositive(t.CapacityTargetGiB) || t.CapacityTargetGiB > 10000000 {
		return errors.New("capacityTargetGib must be between 0 (exclusive) and 10000000")
	}
	if t.RunwayDaysCrit < 1 || t.RunwayDaysCrit > 3650 {
		return errors.New("runwayDaysCrit must be between 1 and 3650")
	}
	if t.RunwayDaysWarn < 1 || t.RunwayDaysWarn > 3650 || t.RunwayDaysWarn <= t.RunwayDaysCrit {
		return errors.New("runwayDaysWarn must be greater than runwayDaysCrit and at most 3650")
	}
	return nil
}

// DBHealthScoringPolicy is a persisted admin-governed scoring policy row.
type DBHealthScoringPolicy struct {
	ID              uint64                    `json:"id"`
	ScopeKey        string                    `json:"scopeKey"`
	Weights         DBHealthScoringWeights    `json:"weights"`
	Thresholds      DBHealthScoringThresholds `json:"thresholds"`
	UpdatedByUserID *uint64                   `json:"updatedByUserId"`
	Version         uint64                    `json:"version"`
	CreatedAt       time.Time                 `json:"createdAt"`
	UpdatedAt       time.Time                 `json:"updatedAt"`
}

// DBHealthScoringPolicyTemplate describes the built-in fallback default policy.
type DBHealthScoringPolicyTemplate struct {
	ScopeKey   string                    `json:"scopeKey"`
	Weights    DBHealthScoringWeights    `json:"weights"`
	Thresholds DBHealthScoringThresholds `json:"thresholds"`
}

// DBHealthScoringPolicyListResponse is returned by GET /admin/db-health-scoring-policies.
type DBHealthScoringPolicyListResponse struct {
	Items          []DBHealthScoringPolicy       `json:"items"`
	BuiltInDefault DBHealthScoringPolicyTemplate `json:"builtInDefault"`
}

// DBHealthScoringPolicyUpsertRequest is the request body for PUT /admin/db-health-scoring-policies/{scopeKey}.
type DBHealthScoringPolicyUpsertRequest struct {
	Weights         DBHealthScoringWeights    `json:"weights"`
	Thresholds      DBHealthScoringThresholds `json:"thresholds"`
	ExpectedVersion *uint64                   `json:"expectedVersion,omitempty"`
}

// DBFleetHealthCounts aggregates fleet grade distribution for /databases posture bar.
type DBFleetHealthCounts struct {
	Total    int `json:"total"`
	GradeA   int `json:"gradeA"`
	GradeB   int `json:"gradeB"`
	GradeC   int `json:"gradeC"`
	GradeD   int `json:"gradeD"`
	GradeF   int `json:"gradeF"`
	Unscored int `json:"unscored"`
}

// DBFleetHealthSummaryItem summarizes one scoped database target's latest persisted health profile.
type DBFleetHealthSummaryItem struct {
	ResourceID                 uint64     `json:"resourceId"`
	ResourceName               string     `json:"resourceName"`
	Engine                     string     `json:"engine"`
	TargetGeneration           uint64     `json:"targetGeneration"`
	OverallScore               *int       `json:"overallScore"`
	Grade                      string     `json:"grade"`
	ScoreDelta24h              *int       `json:"scoreDelta24h"`
	CriticalFindings           int        `json:"criticalFindings"`
	WarningFindings            int        `json:"warningFindings"`
	TotalStorageBytes          *uint64    `json:"totalStorageBytes"`
	DaysUntilCapacityThreshold *uint32    `json:"daysUntilCapacityThreshold"`
	CapabilityStatus           string     `json:"capabilityStatus"`
	CapturedAt                 *time.Time `json:"capturedAt"`
}

// DBFleetHealthSummaryResponse is returned by GET /databases/health-summary.
type DBFleetHealthSummaryResponse struct {
	GeneratedAt time.Time                  `json:"generatedAt"`
	Counts      DBFleetHealthCounts        `json:"counts"`
	Items       []DBFleetHealthSummaryItem `json:"items"`
}

// DBHealthDimensionScore represents one weighted scoring dimension.
type DBHealthDimensionScore struct {
	Key       string `json:"key"`
	Score     *int   `json:"score"`
	Weight    int    `json:"weight"`
	Deduction int    `json:"deduction"`
	Status    string `json:"status"`
	Summary   string `json:"summary"`
}

// DBHealthCheckStatus reports honest per-check telemetry availability.
type DBHealthCheckStatus struct {
	CheckKey string  `json:"checkKey"`
	Status   string  `json:"status"`
	Reason   *string `json:"reason"`
}

// DBHealthActionHint provides a safe internal deep link and optional suggested SQL.
type DBHealthActionHint struct {
	Kind          string  `json:"kind"`
	Label         string  `json:"label"`
	Href          string  `json:"href"`
	LifecycleHref *string `json:"lifecycleHref"`
	SuggestedSQL  *string `json:"suggestedSql"`
}

// DBHealthFinding is one zero-PII actionable health finding.
type DBHealthFinding struct {
	ID           string             `json:"id"`
	Code         string             `json:"code"`
	Dimension    string             `json:"dimension"`
	Severity     string             `json:"severity"`
	Deduction    int                `json:"deduction"`
	DatabaseName string             `json:"databaseName"`
	TableName    string             `json:"tableName"`
	ObjectName   *string            `json:"objectName"`
	Title        string             `json:"title"`
	Summary      string             `json:"summary"`
	Metrics      map[string]any     `json:"metrics"`
	ActionHint   DBHealthActionHint `json:"actionHint"`
}

// DBHealthCapacityPoint is one timestamped total-storage aggregate point.
type DBHealthCapacityPoint struct {
	CapturedAt time.Time `json:"capturedAt"`
	TotalBytes uint64    `json:"totalBytes"`
	DataBytes  uint64    `json:"dataBytes"`
	IndexBytes uint64    `json:"indexBytes"`
}

// DBHealthCapacityForecast models linear-regression capacity growth and runway.
type DBHealthCapacityForecast struct {
	TotalStorageBytes         *uint64                 `json:"totalStorageBytes"`
	ThresholdBytes            uint64                  `json:"thresholdBytes"`
	EstimatedDailyGrowthBytes *int64                  `json:"estimatedDailyGrowthBytes"`
	DaysUntilThreshold        *uint32                 `json:"daysUntilThreshold"`
	SampleCount               int                     `json:"sampleCount"`
	Status                    string                  `json:"status"`
	Reason                    *string                 `json:"reason"`
	Series                    []DBHealthCapacityPoint `json:"series"`
}

// DBHealthWorkloadTableItem ranks hot/cold tables over the last 24h from Phase 1 workload snapshots.
type DBHealthWorkloadTableItem struct {
	TableKey       string  `json:"tableKey"`
	DatabaseName   string  `json:"databaseName"`
	TableName      string  `json:"tableName"`
	Tier           string  `json:"tier"`
	TotalWrites24h uint64  `json:"totalWrites24h"`
	TotalReads24h  uint64  `json:"totalReads24h"`
	WriteRatioPct  float64 `json:"writeRatioPct"`
	LifecycleHref  string  `json:"lifecycleHref"`
}

// DBHealthDiurnalHourItem summarizes UTC hour-of-day read/write volume over the last 24h.
type DBHealthDiurnalHourItem struct {
	HourUTC     int    `json:"hourUtc"`
	WriteRows   uint64 `json:"writeRows"`
	ReadRows    uint64 `json:"readRows"`
	SampleCount int    `json:"sampleCount"`
}

// DBHealthWorkloadProfile carries hot/cold table classification and 24h UTC diurnal curve.
type DBHealthWorkloadProfile struct {
	Status          string                      `json:"status"`
	HotTables       []DBHealthWorkloadTableItem `json:"hotTables"`
	ColdTables      []DBHealthWorkloadTableItem `json:"coldTables"`
	DiurnalUTCHours []DBHealthDiurnalHourItem   `json:"diurnalUtcHours"`
	PeakHourUTC     *int                        `json:"peakHourUtc"`
	QuietHourUTC    *int                        `json:"quietHourUtc"`
}

// DBHealthScoreHistoryPoint is one historical score sample for trend charts.
type DBHealthScoreHistoryPoint struct {
	CapturedAt   time.Time `json:"capturedAt"`
	OverallScore *int      `json:"overallScore"`
	Grade        string    `json:"grade"`
}

// DBHealthProfileResponse is returned by GET /databases/{id}/health-profile.
type DBHealthProfileResponse struct {
	ResourceID            uint64                      `json:"resourceId"`
	ResourceName          string                      `json:"resourceName"`
	Engine                string                      `json:"engine"`
	TargetGeneration      uint64                      `json:"targetGeneration"`
	CapturedAt            *time.Time                  `json:"capturedAt"`
	CapabilityStatus      string                      `json:"capabilityStatus"`
	CapabilityReason      *string                     `json:"capabilityReason"`
	WholeInstanceRedacted bool                        `json:"wholeInstanceRedacted"`
	OverallScore          *int                        `json:"overallScore"`
	Grade                 string                      `json:"grade"`
	ScoreDelta24h         *int                        `json:"scoreDelta24h"`
	PolicyScopeKey        string                      `json:"policyScopeKey"`
	PolicyVersion         uint64                      `json:"policyVersion"`
	Dimensions            []DBHealthDimensionScore    `json:"dimensions"`
	Checks                []DBHealthCheckStatus       `json:"checks"`
	Findings              []DBHealthFinding           `json:"findings"`
	CapacityForecast      DBHealthCapacityForecast    `json:"capacityForecast"`
	WorkloadProfile       DBHealthWorkloadProfile     `json:"workloadProfile"`
	ScoreHistory          []DBHealthScoreHistoryPoint `json:"scoreHistory"`
}

// DBHealthProfileStoredPayload is the sanitized JSON persisted in db_health_profile_snapshots.profile_json.
type DBHealthProfileStoredPayload struct {
	CapabilityReason *string                  `json:"capabilityReason,omitempty"`
	Dimensions       []DBHealthDimensionScore `json:"dimensions"`
	Checks           []DBHealthCheckStatus    `json:"checks"`
	Findings         []DBHealthFinding        `json:"findings"`
	CapacityForecast DBHealthCapacityForecast `json:"capacityForecast"`
	WorkloadProfile  DBHealthWorkloadProfile  `json:"workloadProfile"`
	CriticalFindings int                      `json:"criticalFindings"`
	WarningFindings  int                      `json:"warningFindings"`
}

// DBHealthProfileSnapshotRow is the persisted row projection of db_health_profile_snapshots.
type DBHealthProfileSnapshotRow struct {
	ID                         uint64
	ResourceID                 uint64
	TargetGeneration           uint64
	Engine                     string
	CapturedAt                 time.Time
	CapabilityStatus           string
	OverallScore               *int
	Grade                      string
	PolicyScopeKey             string
	PolicyVersion              uint64
	TotalStorageBytes          *uint64
	EstimatedDailyGrowthBytes  *int64
	DaysUntilCapacityThreshold *uint32
	Profile                    DBHealthProfileStoredPayload
}

// NormalizeDBHealthProfileResponse guarantees non-nil arrays so JSON responses never emit null lists.
func NormalizeDBHealthProfileResponse(resp *DBHealthProfileResponse) {
	if resp == nil {
		return
	}
	if resp.Dimensions == nil {
		resp.Dimensions = []DBHealthDimensionScore{}
	}
	if resp.Checks == nil {
		resp.Checks = []DBHealthCheckStatus{}
	}
	if resp.Findings == nil {
		resp.Findings = []DBHealthFinding{}
	}
	for i := range resp.Findings {
		if resp.Findings[i].Metrics == nil {
			resp.Findings[i].Metrics = map[string]any{}
		}
	}
	if resp.CapacityForecast.Series == nil {
		resp.CapacityForecast.Series = []DBHealthCapacityPoint{}
	}
	if resp.WorkloadProfile.HotTables == nil {
		resp.WorkloadProfile.HotTables = []DBHealthWorkloadTableItem{}
	}
	if resp.WorkloadProfile.ColdTables == nil {
		resp.WorkloadProfile.ColdTables = []DBHealthWorkloadTableItem{}
	}
	if resp.WorkloadProfile.DiurnalUTCHours == nil {
		resp.WorkloadProfile.DiurnalUTCHours = []DBHealthDiurnalHourItem{}
	}
	if resp.ScoreHistory == nil {
		resp.ScoreHistory = []DBHealthScoreHistoryPoint{}
	}
}
