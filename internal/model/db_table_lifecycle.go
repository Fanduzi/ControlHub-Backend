package model

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Closed lifecycle event types.
const (
	DBLifecycleEventSchemaChange         = "schema_change"
	DBLifecycleEventSQLChange            = "sql_change"
	DBLifecycleEventSQLRollout           = "sql_rollout"
	DBLifecycleEventMaintenanceExecution = "maintenance_execution"
	DBLifecycleEventDisclosurePolicy     = "disclosure_policy"
)

// Closed unified diff line kinds.
const (
	DBSchemaDiffLineContext = "context"
	DBSchemaDiffLineAdded   = "added"
	DBSchemaDiffLineRemoved = "removed"
)

// Lifecycle query and DDL normalization limits.
const (
	DefaultDBTableLifecycleDays = 30
	MinDBTableLifecycleDays     = 1
	MaxDBTableLifecycleDays     = 90
	MaxCanonicalDDLBytes        = 256 * 1024
	MaxLifecycleIdentLen        = 128
)

// ValidateDBLifecycleEventType validates one eventType enum token.
func ValidateDBLifecycleEventType(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	switch v {
	case DBLifecycleEventSchemaChange,
		DBLifecycleEventSQLChange,
		DBLifecycleEventSQLRollout,
		DBLifecycleEventMaintenanceExecution,
		DBLifecycleEventDisclosurePolicy:
		return v, nil
	default:
		return "", fmt.Errorf("eventType must be one of schema_change, sql_change, sql_rollout, maintenance_execution, or disclosure_policy")
	}
}

// ParseDBLifecycleEventTypes parses an optional single or comma-separated eventType filter.
func ParseDBLifecycleEventTypes(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	parts := strings.Split(trimmed, ",")
	seen := make(map[string]struct{}, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		v, err := ValidateDBLifecycleEventType(p)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[v]; !dup {
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return out, nil
}

// DBTableLifecycleQuery holds validated parameters for GET /databases/{id}/tables/lifecycle.
type DBTableLifecycleQuery struct {
	Database   string
	Table      string
	Days       int
	EventTypes []string
	Refresh    bool
}

// ValidateAndNormalize enforces strict identifier, days, and eventType bounds.
func (q DBTableLifecycleQuery) ValidateAndNormalize() (DBTableLifecycleQuery, error) {
	out := q
	out.Database = strings.TrimSpace(out.Database)
	out.Table = strings.TrimSpace(out.Table)
	if out.Table == "" {
		return out, errors.New("table is required")
	}
	if !isValidLifecycleIdent(out.Table) {
		return out, fmt.Errorf("table must be a valid UTF-8 identifier of at most %d characters", MaxLifecycleIdentLen)
	}
	if out.Database != "" && !isValidLifecycleIdent(out.Database) {
		return out, fmt.Errorf("database must be a valid UTF-8 identifier of at most %d characters", MaxLifecycleIdentLen)
	}
	if out.Days == 0 {
		out.Days = DefaultDBTableLifecycleDays
	}
	if out.Days < MinDBTableLifecycleDays || out.Days > MaxDBTableLifecycleDays {
		return out, fmt.Errorf("days must be between %d and %d", MinDBTableLifecycleDays, MaxDBTableLifecycleDays)
	}
	if len(out.EventTypes) > 0 {
		validated := make([]string, 0, len(out.EventTypes))
		seen := make(map[string]struct{}, len(out.EventTypes))
		for _, et := range out.EventTypes {
			v, err := ValidateDBLifecycleEventType(et)
			if err != nil {
				return out, err
			}
			if _, dup := seen[v]; !dup {
				seen[v] = struct{}{}
				validated = append(validated, v)
			}
		}
		out.EventTypes = validated
	}
	return out, nil
}

func isValidLifecycleIdent(s string) bool {
	if utf8.RuneCountInString(s) > MaxLifecycleIdentLen || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// DBTableSizeSnapshotRow represents one persisted row in db_table_size_snapshots.
type DBTableSizeSnapshotRow struct {
	ID               uint64
	ResourceID       uint64
	TargetGeneration uint64
	Engine           string
	CapturedAt       time.Time
	DatabaseName     string
	TableName        string
	DataBytes        uint64
	IndexBytes       uint64
	FreeOrDeadBytes  *uint64
	EstimatedRows    uint64
	BloatRatioPct    *float64
}

// DBTableSchemaSnapshotRow represents one persisted row in db_table_schema_snapshots.
type DBTableSchemaSnapshotRow struct {
	ID                 uint64
	ResourceID         uint64
	TargetGeneration   uint64
	Engine             string
	DatabaseName       string
	TableName          string
	VersionNumber      uint32
	CanonicalDDLSHA256 string
	CanonicalDDL       string
	CapturedAt         time.Time
}

// DBTableStoragePoint is one point on a single table's storage & row curve.
type DBTableStoragePoint struct {
	CapturedAt      time.Time `json:"capturedAt"`
	DataBytes       uint64    `json:"dataBytes"`
	IndexBytes      uint64    `json:"indexBytes"`
	FreeOrDeadBytes *uint64   `json:"freeOrDeadBytes"`
	EstimatedRows   uint64    `json:"estimatedRows"`
	BloatRatioPct   *float64  `json:"bloatRatioPct"`
}

// DBTableStorageSummary aggregates current size metrics, growth slope, and time series.
type DBTableStorageSummary struct {
	CurrentDataBytes          *uint64               `json:"currentDataBytes"`
	CurrentIndexBytes         *uint64               `json:"currentIndexBytes"`
	CurrentFreeOrDeadBytes    *uint64               `json:"currentFreeOrDeadBytes"`
	CurrentEstimatedRows      *uint64               `json:"currentEstimatedRows"`
	CurrentBloatRatioPct      *float64              `json:"currentBloatRatioPct"`
	EstimatedDailyGrowthBytes *int64                `json:"estimatedDailyGrowthBytes"`
	Series                    []DBTableStoragePoint `json:"series"`
}

// DBTableSchemaDiffLine is one line in an adjacent canonical DDL unified diff.
type DBTableSchemaDiffLine struct {
	Kind string `json:"kind"`
	Line string `json:"line"`
}

// DBTableSchemaVersion represents one deduplicated canonical DDL version and diff from previous version.
type DBTableSchemaVersion struct {
	ID                    uint64                  `json:"id"`
	VersionNumber         uint32                  `json:"versionNumber"`
	CapturedAt            time.Time               `json:"capturedAt"`
	CanonicalDDLSHA256    string                  `json:"canonicalDdlSha256"`
	CanonicalDDL          string                  `json:"canonicalDdl"`
	PreviousVersionNumber *uint32                 `json:"previousVersionNumber"`
	DiffLines             []DBTableSchemaDiffLine `json:"diffLines"`
	AddedLines            int                     `json:"addedLines"`
	RemovedLines          int                     `json:"removedLines"`
}

// DBTableLifecycleEvent is one chronologically ordered lifecycle timeline event.
type DBTableLifecycleEvent struct {
	ID                  string    `json:"id"`
	EventType           string    `json:"eventType"`
	OccurredAt          time.Time `json:"occurredAt"`
	Title               string    `json:"title"`
	Status              string    `json:"status"`
	ActorLabel          *string   `json:"actorLabel"`
	Summary             string    `json:"summary"`
	Href                *string   `json:"href"`
	SchemaVersionNumber *uint32   `json:"schemaVersionNumber"`
}

// DBTableUpstreamService represents one upstream impacted service from BlastRadiusService,
// strictly redacted to a minimal stub when outside the caller's live AccessScope.
type DBTableUpstreamService struct {
	ResourceID      uint64  `json:"resourceId"`
	DisplayName     *string `json:"displayName"`
	ResourceType    *string `json:"resourceType"`
	EnvironmentSlug *string `json:"environmentSlug"`
	OwningTeamName  *string `json:"owningTeamName"`
	HopDistance     int     `json:"hopDistance"`
	Restricted      bool    `json:"restricted"`
}

// DBTableLifecycleResponse is returned by GET /databases/{id}/tables/lifecycle.
type DBTableLifecycleResponse struct {
	ResourceID                uint64                   `json:"resourceId"`
	ResourceName              string                   `json:"resourceName"`
	Engine                    string                   `json:"engine"`
	TargetGeneration          uint64                   `json:"targetGeneration"`
	DatabaseName              string                   `json:"databaseName"`
	TableName                 string                   `json:"tableName"`
	Days                      int                      `json:"days"`
	CapabilityStatus          string                   `json:"capabilityStatus"`
	CapabilityReason          *string                  `json:"capabilityReason"`
	StorageSummary            DBTableStorageSummary    `json:"storageSummary"`
	SchemaVersions            []DBTableSchemaVersion   `json:"schemaVersions"`
	Events                    []DBTableLifecycleEvent  `json:"events"`
	UpstreamServices          []DBTableUpstreamService `json:"upstreamServices"`
	UpstreamServicesTruncated bool                     `json:"upstreamServicesTruncated"`
}

// NormalizeDBTableLifecycleResponse guarantees non-nil arrays so JSON responses never emit null lists.
func NormalizeDBTableLifecycleResponse(resp *DBTableLifecycleResponse) {
	if resp == nil {
		return
	}
	if resp.StorageSummary.Series == nil {
		resp.StorageSummary.Series = []DBTableStoragePoint{}
	}
	if resp.SchemaVersions == nil {
		resp.SchemaVersions = []DBTableSchemaVersion{}
	}
	for i := range resp.SchemaVersions {
		if resp.SchemaVersions[i].DiffLines == nil {
			resp.SchemaVersions[i].DiffLines = []DBTableSchemaDiffLine{}
		}
	}
	if resp.Events == nil {
		resp.Events = []DBTableLifecycleEvent{}
	}
	if resp.UpstreamServices == nil {
		resp.UpstreamServices = []DBTableUpstreamService{}
	}
}
