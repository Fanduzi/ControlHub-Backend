package model

import "time"

// Closed trigger sources for incident_forensics_snapshots.
const (
	ForensicsTriggerAlertCreated       = "alert_created"
	ForensicsTriggerAlertEscalated     = "alert_escalated"
	ForensicsTriggerDBDiagAutoIncident = "db_diag_auto_incident"
	ForensicsTriggerManual             = "manual"
)

// Closed honest capture statuses for incident_forensics_snapshots.
const (
	ForensicsStatusSucceeded        = "succeeded"
	ForensicsStatusPartial          = "partial"
	ForensicsStatusTimeout          = "timeout"
	ForensicsStatusUnconfigured     = "unconfigured"
	ForensicsStatusPermissionDenied = "permission_denied"
	ForensicsStatusUnreachable      = "unreachable"
	ForensicsStatusUnsupported      = "unsupported"
	ForensicsStatusDrift            = "drift"
)

// Closed deterministic RCA conclusion severity values.
const (
	ForensicsRCASeverityCritical = "critical"
	ForensicsRCASeverityWarning  = "warning"
	ForensicsRCASeverityInfo     = "info"
)

// Closed deterministic RCA rule codes (9 rules).
const (
	ForensicsRCALockBlockingChain        = "lock_blocking_chain"
	ForensicsRCAWriteStormReplicationLag = "write_storm_replication_lag"
	ForensicsRCATableWriteStorm          = "table_write_storm"
	ForensicsRCALongRunningTransaction   = "long_running_transaction"
	ForensicsRCADeadlockBurst            = "deadlock_burst"
	ForensicsRCAPGXIDOrSlotPressure      = "pg_xid_or_slot_pressure"
	ForensicsRCACorrelatedRecentChange   = "correlated_recent_change"
	ForensicsRCAConnectionSaturation     = "connection_saturation"
	ForensicsRCATelemetryIncomplete      = "telemetry_incomplete"
)

// ForensicsRCAEvidence is one labeled sanitized evidence fact backing an RCA conclusion.
type ForensicsRCAEvidence struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// ForensicsRCAConclusion is one deterministic root-cause finding with confidence 0..100.
type ForensicsRCAConclusion struct {
	Code              string                 `json:"code"`
	Severity          string                 `json:"severity"`
	Confidence        int                    `json:"confidence"`
	Title             string                 `json:"title"`
	Summary           string                 `json:"summary"`
	Evidence          []ForensicsRCAEvidence `json:"evidence"`
	RecommendedAction string                 `json:"recommendedAction"`
	DiagnosticsPath   string                 `json:"diagnosticsPath"`
}

// ForensicsSessionStateItem aggregates active session counts by sanitized engine state.
type ForensicsSessionStateItem struct {
	State string `json:"state"`
	Count int    `json:"count"`
}

// ForensicsRootBlocker summarizes one root blocking session (zero raw SQL literals).
type ForensicsRootBlocker struct {
	SessionID     string  `json:"sessionId"`
	Command       string  `json:"command"`
	State         string  `json:"state"`
	DurationSec   uint64  `json:"durationSec"`
	BlockedCount  int     `json:"blockedCount"`
	SQLDigestText *string `json:"sqlDigestText"`
}

// ForensicsLongTransaction summarizes one long-running open transaction (zero raw SQL literals).
type ForensicsLongTransaction struct {
	TrxID         string  `json:"trxId"`
	SessionID     string  `json:"sessionId"`
	AgeSec        uint64  `json:"ageSec"`
	State         string  `json:"state"`
	SQLDigestText *string `json:"sqlDigestText"`
}

// ForensicsReplicationSummary captures replication lag, PG slot, and XID freeze state.
type ForensicsReplicationSummary struct {
	Role                   string   `json:"role"`
	Status                 string   `json:"status"`
	MaxLagMs               *int64   `json:"maxLagMs"`
	PGInactiveSlotCount    *uint64  `json:"pgInactiveSlotCount"`
	PGMaxXIDFreezeRatioPct *float64 `json:"pgMaxXidFreezeRatioPct"`
}

// ForensicsWriteStormTable summarizes one hot write table captured in the forensics window.
type ForensicsWriteStormTable struct {
	TableKey      string   `json:"tableKey"`
	DatabaseName  string   `json:"databaseName"`
	TableName     string   `json:"tableName"`
	DominantOp    string   `json:"dominantOp"`
	RowsAffected  uint64   `json:"rowsAffected"`
	WriteSharePct float64  `json:"writeSharePct"`
	SurgeRatio    *float64 `json:"surgeRatio"`
}

// ForensicsCorrelatedChange links a recent in-scope change, rollout, deployment, or execution.
type ForensicsCorrelatedChange struct {
	Kind       string    `json:"kind"`
	ID         uint64    `json:"id"`
	Key        string    `json:"key"`
	Title      string    `json:"title"`
	Status     string    `json:"status"`
	OccurredAt time.Time `json:"occurredAt"`
	Href       string    `json:"href"`
}

// ForensicsSnapshotPayload is the zero-PII black-box evidence JSON stored on incident_forensics_snapshots.
type ForensicsSnapshotPayload struct {
	OverviewStatus    string                      `json:"overviewStatus"`
	ActiveSessions    *uint64                     `json:"activeSessions"`
	BlockedSessions   *uint64                     `json:"blockedSessions"`
	MaxLockWaitMs     *uint64                     `json:"maxLockWaitMs"`
	MaxTrxAgeSec      *uint64                     `json:"maxTrxAgeSec"`
	ReplicationLagMs  *int64                      `json:"replicationLagMs"`
	DeadlockDelta     *uint64                     `json:"deadlockDelta"`
	SessionStates     []ForensicsSessionStateItem `json:"sessionStates"`
	RootBlockers      []ForensicsRootBlocker      `json:"rootBlockers"`
	LongTransactions  []ForensicsLongTransaction  `json:"longTransactions"`
	Replication       ForensicsReplicationSummary `json:"replication"`
	WriteStormTables  []ForensicsWriteStormTable  `json:"writeStormTables"`
	CorrelatedChanges []ForensicsCorrelatedChange `json:"correlatedChanges"`
	CooldownReused    bool                        `json:"cooldownReused"`
}

// IncidentForensicsSnapshot is one complete forensics snapshot with RCA conclusions.
type IncidentForensicsSnapshot struct {
	ID                   uint64                   `json:"id"`
	IncidentID           uint64                   `json:"incidentId"`
	AlertID              *uint64                  `json:"alertId"`
	ResourceID           *uint64                  `json:"resourceId"`
	TargetGeneration     *uint64                  `json:"targetGeneration"`
	Engine               string                   `json:"engine"`
	TriggerSource        string                   `json:"triggerSource"`
	CaptureStatus        string                   `json:"captureStatus"`
	CapturedAt           time.Time                `json:"capturedAt"`
	IsClone              bool                     `json:"-"`
	SourceCapturedAt     *time.Time               `json:"-"`
	CaptureDurationMs    uint64                   `json:"captureDurationMs"`
	SummaryHeadline      string                   `json:"summaryHeadline"`
	PrimaryRootCauseCode *string                  `json:"primaryRootCauseCode"`
	PrimaryConfidence    int                      `json:"primaryConfidence"`
	ErrorCode            *string                  `json:"errorCode"`
	ErrorSummary         *string                  `json:"errorSummary"`
	CreatedByUserID      *uint64                  `json:"createdByUserId"`
	RCAConclusions       []ForensicsRCAConclusion `json:"rcaConclusions"`
	Snapshot             ForensicsSnapshotPayload `json:"snapshot"`
}

// IncidentForensicsHistoryItem is one summary entry in GET /incidents/{id}/forensics history.
type IncidentForensicsHistoryItem struct {
	ID                   uint64    `json:"id"`
	TriggerSource        string    `json:"triggerSource"`
	CaptureStatus        string    `json:"captureStatus"`
	CapturedAt           time.Time `json:"capturedAt"`
	CaptureDurationMs    uint64    `json:"captureDurationMs"`
	SummaryHeadline      string    `json:"summaryHeadline"`
	PrimaryRootCauseCode *string   `json:"primaryRootCauseCode"`
	PrimaryConfidence    int       `json:"primaryConfidence"`
}

// IncidentForensicsResponse is returned by GET /incidents/{id}/forensics.
type IncidentForensicsResponse struct {
	IncidentID            uint64                         `json:"incidentId"`
	ResourceID            *uint64                        `json:"resourceId"`
	ResourceName          *string                        `json:"resourceName"`
	ResourceType          *string                        `json:"resourceType"`
	ResourceRestricted    bool                           `json:"resourceRestricted"`
	WholeInstanceRedacted bool                           `json:"wholeInstanceRedacted"`
	CanManualCapture      bool                           `json:"canManualCapture"`
	CooldownRemainingSec  int                            `json:"cooldownRemainingSec"`
	Latest                *IncidentForensicsSnapshot     `json:"latest"`
	History               []IncidentForensicsHistoryItem `json:"history"`
}

// IncidentForensicsCaptureResponse is returned by POST /incidents/{id}/forensics/capture.
type IncidentForensicsCaptureResponse struct {
	Snapshot             IncidentForensicsSnapshot `json:"snapshot"`
	ReusedExisting       bool                      `json:"reusedExisting"`
	CooldownRemainingSec int                       `json:"cooldownRemainingSec"`
}
