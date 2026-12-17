package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Closed scheduled job kind allowlist (ADR-4).
const (
	ScheduledJobKindActiveHealthProbe  = "active_health_probe"
	ScheduledJobKindTLSCertScan        = "tls_cert_scan"
	ScheduledJobKindExpiryRadarSweep   = "expiry_radar_sweep"
	ScheduledJobKindRunbookDryRun      = "runbook_dry_run"
	ScheduledJobKindDBDiagnosticsSweep = "db_diagnostics_sweep"
	ScheduledJobKindDBHealthDigest     = "db_health_digest"
)

// Closed scheduled job status and run lifecycle states.
const (
	ScheduledJobStatusIdle    = "idle"
	ScheduledJobStatusRunning = "running"

	ScheduledJobRunStatusRunning      = "running"
	ScheduledJobRunStatusSucceeded    = "succeeded"
	ScheduledJobRunStatusFailed       = "failed"
	ScheduledJobRunStatusLeaseExpired = "lease_expired"

	ScheduledJobTriggerSchedule = "schedule"
	ScheduledJobTriggerManual   = "manual"
)

// Scheduler safety bounds (ADR-3 / ADR-4).
const (
	MaxScheduledJobsWorkspace          = 100
	MaxScheduledJobNameRunes           = 128
	MaxScheduledJobDescriptionRunes    = 500
	MaxScheduledJobConfigBytes         = 8192
	MaxScheduledJobTargetsPerRun       = 200
	DefaultScheduledJobTimeoutSeconds  = 5
	MaxScheduledJobTimeoutSeconds      = 15
	DefaultScheduledJobListPageSize    = 20
	MaxScheduledJobListPageSize        = 100
	DefaultScheduledJobRunListPageSize = 20
	MaxScheduledJobRunListPageSize     = 100
	ManualScheduledJobTriggerCooldown  = 15 * time.Second
)

// ValidateScheduledJobKind validates and normalizes a closed scheduled job kind.
func ValidateScheduledJobKind(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case ScheduledJobKindActiveHealthProbe,
		ScheduledJobKindTLSCertScan,
		ScheduledJobKindExpiryRadarSweep,
		ScheduledJobKindRunbookDryRun,
		ScheduledJobKindDBDiagnosticsSweep,
		ScheduledJobKindDBHealthDigest:
		return v, nil
	default:
		return "", errors.New("jobKind must be one of active_health_probe, tls_cert_scan, expiry_radar_sweep, runbook_dry_run, db_diagnostics_sweep, db_health_digest")
	}
}

// MinCadenceForScheduledJobKind returns the mandatory minimum recurrence floor (ADR-4).
func MinCadenceForScheduledJobKind(kind string) time.Duration {
	switch kind {
	case ScheduledJobKindActiveHealthProbe, ScheduledJobKindDBDiagnosticsSweep:
		return 60 * time.Second
	case ScheduledJobKindTLSCertScan,
		ScheduledJobKindExpiryRadarSweep,
		ScheduledJobKindRunbookDryRun,
		ScheduledJobKindDBHealthDigest:
		return 5 * time.Minute
	default:
		return 5 * time.Minute
	}
}

// ActiveHealthProbeJobConfig is the closed config schema for active_health_probe jobs.
type ActiveHealthProbeJobConfig struct {
	IncludeDefaultTargets bool `json:"includeDefaultTargets"`
	TimeoutSeconds        int  `json:"timeoutSeconds"`
	MaxTargets            int  `json:"maxTargets"`
}

// TLSCertScanJobConfig is the closed config schema for tls_cert_scan jobs.
type TLSCertScanJobConfig struct {
	TimeoutSeconds int `json:"timeoutSeconds"`
	MaxTargets     int `json:"maxTargets"`
}

// ExpiryRadarSweepJobConfig is the closed config schema for expiry_radar_sweep jobs.
type ExpiryRadarSweepJobConfig struct {
	HorizonDays                int  `json:"horizonDays"`
	AutoCreateProdTLSIncidents bool `json:"autoCreateProdTlsIncidents"`
}

// RunbookDryRunJobConfig is the closed config schema for strictly side-effect-free
// runbook_dry_run preflight verification jobs.
type RunbookDryRunJobConfig struct {
	RunbookID  uint64         `json:"runbookId"`
	Version    *uint32        `json:"version,omitempty"`
	ResourceID *uint64        `json:"resourceId,omitempty"`
	Params     map[string]any `json:"params,omitempty"`
}

// DBDiagnosticsSweepJobConfig is the closed non-secret config schema for
// db_diagnostics_sweep HA scheduled jobs.
type DBDiagnosticsSweepJobConfig struct {
	MaxTargetsPerRun int `json:"maxTargetsPerRun"`
	RetentionDays    int `json:"retentionDays"`
}

const (
	DefaultDBDiagSweepMaxTargets = 20
	MaxDBDiagSweepTargetsPerRun  = 100
	DefaultDBDiagRetentionDays   = 30
	MinDBDiagRetentionDays       = 1
	MaxDBDiagRetentionDays       = 365
)

// ValidateAndCanonicalizeScheduledJobConfig parses raw JSON strictly against
// the closed schema for kind, applies safe defaults/bounds, and returns the
// canonical JSON string.
func ValidateAndCanonicalizeScheduledJobConfig(kind string, raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		trimmed = []byte("{}")
	}
	if len(trimmed) > MaxScheduledJobConfigBytes {
		return "", fmt.Errorf("configJson exceeds %d bytes", MaxScheduledJobConfigBytes)
	}
	if trimmed[0] != '{' {
		return "", errors.New("configJson must be a JSON object")
	}

	switch kind {
	case ScheduledJobKindActiveHealthProbe:
		var cfg ActiveHealthProbeJobConfig
		if err := decodeStrictJSON(trimmed, &cfg); err != nil {
			return "", fmt.Errorf("invalid active_health_probe configJson: %w", err)
		}
		if cfg.TimeoutSeconds == 0 {
			cfg.TimeoutSeconds = DefaultScheduledJobTimeoutSeconds
		}
		if cfg.TimeoutSeconds < 1 || cfg.TimeoutSeconds > MaxScheduledJobTimeoutSeconds {
			return "", fmt.Errorf("configJson.timeoutSeconds must be between 1 and %d", MaxScheduledJobTimeoutSeconds)
		}
		if cfg.MaxTargets == 0 {
			cfg.MaxTargets = MaxScheduledJobTargetsPerRun
		}
		if cfg.MaxTargets < 1 || cfg.MaxTargets > MaxScheduledJobTargetsPerRun {
			return "", fmt.Errorf("configJson.maxTargets must be between 1 and %d", MaxScheduledJobTargetsPerRun)
		}
		out, err := json.Marshal(cfg)
		return string(out), err

	case ScheduledJobKindTLSCertScan:
		var cfg TLSCertScanJobConfig
		if err := decodeStrictJSON(trimmed, &cfg); err != nil {
			return "", fmt.Errorf("invalid tls_cert_scan configJson: %w", err)
		}
		if cfg.TimeoutSeconds == 0 {
			cfg.TimeoutSeconds = DefaultScheduledJobTimeoutSeconds
		}
		if cfg.TimeoutSeconds < 1 || cfg.TimeoutSeconds > MaxScheduledJobTimeoutSeconds {
			return "", fmt.Errorf("configJson.timeoutSeconds must be between 1 and %d", MaxScheduledJobTimeoutSeconds)
		}
		if cfg.MaxTargets == 0 {
			cfg.MaxTargets = MaxScheduledJobTargetsPerRun
		}
		if cfg.MaxTargets < 1 || cfg.MaxTargets > MaxScheduledJobTargetsPerRun {
			return "", fmt.Errorf("configJson.maxTargets must be between 1 and %d", MaxScheduledJobTargetsPerRun)
		}
		out, err := json.Marshal(cfg)
		return string(out), err

	case ScheduledJobKindExpiryRadarSweep:
		var cfg ExpiryRadarSweepJobConfig
		if err := decodeStrictJSON(trimmed, &cfg); err != nil {
			return "", fmt.Errorf("invalid expiry_radar_sweep configJson: %w", err)
		}
		if cfg.HorizonDays == 0 {
			cfg.HorizonDays = DefaultExpiryHorizonDays
		}
		if cfg.HorizonDays < 1 || cfg.HorizonDays > MaxExpiryHorizonDays {
			return "", fmt.Errorf("configJson.horizonDays must be between 1 and %d", MaxExpiryHorizonDays)
		}
		out, err := json.Marshal(cfg)
		return string(out), err

	case ScheduledJobKindRunbookDryRun:
		var cfg RunbookDryRunJobConfig
		if err := decodeStrictJSON(trimmed, &cfg); err != nil {
			return "", fmt.Errorf("invalid runbook_dry_run configJson: %w", err)
		}
		if cfg.RunbookID == 0 {
			return "", errors.New("configJson.runbookId must be a positive integer")
		}
		if cfg.Version != nil && *cfg.Version == 0 {
			return "", errors.New("configJson.version must be a positive integer")
		}
		if cfg.ResourceID != nil && *cfg.ResourceID == 0 {
			return "", errors.New("configJson.resourceId must be a positive integer")
		}
		out, err := json.Marshal(cfg)
		return string(out), err

	case ScheduledJobKindDBDiagnosticsSweep:
		var cfg DBDiagnosticsSweepJobConfig
		if err := decodeStrictJSON(trimmed, &cfg); err != nil {
			return "", fmt.Errorf("invalid db_diagnostics_sweep configJson: %w", err)
		}
		if cfg.MaxTargetsPerRun == 0 {
			cfg.MaxTargetsPerRun = DefaultDBDiagSweepMaxTargets
		}
		if cfg.MaxTargetsPerRun < 1 || cfg.MaxTargetsPerRun > MaxDBDiagSweepTargetsPerRun {
			return "", fmt.Errorf("configJson.maxTargetsPerRun must be between 1 and %d", MaxDBDiagSweepTargetsPerRun)
		}
		if cfg.RetentionDays == 0 {
			cfg.RetentionDays = DefaultDBDiagRetentionDays
		}
		if cfg.RetentionDays < MinDBDiagRetentionDays || cfg.RetentionDays > MaxDBDiagRetentionDays {
			return "", fmt.Errorf("configJson.retentionDays must be between %d and %d", MinDBDiagRetentionDays, MaxDBDiagRetentionDays)
		}
		out, err := json.Marshal(cfg)
		return string(out), err

	case ScheduledJobKindDBHealthDigest:
		var cfg DBHealthDigestJobConfig
		if err := decodeStrictJSON(trimmed, &cfg); err != nil {
			return "", fmt.Errorf("invalid db_health_digest configJson: %w", err)
		}
		if cfg.LookbackHours == 0 {
			cfg.LookbackHours = DefaultDBHealthDigestLookbackHours
		}
		if cfg.LookbackHours < MinDBHealthDigestLookbackHours || cfg.LookbackHours > MaxDBHealthDigestLookbackHours {
			return "", fmt.Errorf("configJson.lookbackHours must be between %d and %d", MinDBHealthDigestLookbackHours, MaxDBHealthDigestLookbackHours)
		}
		if cfg.TopLimit == 0 {
			cfg.TopLimit = DefaultDBHealthDigestTopLimit
		}
		if cfg.TopLimit < MinDBHealthDigestTopLimit || cfg.TopLimit > MaxDBHealthDigestTopLimit {
			return "", fmt.Errorf("configJson.topLimit must be between %d and %d", MinDBHealthDigestTopLimit, MaxDBHealthDigestTopLimit)
		}
		out, err := json.Marshal(cfg)
		return string(out), err

	default:
		return "", errors.New("unsupported jobKind")
	}
}

func decodeStrictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err == nil {
		return errors.New("unexpected trailing JSON content")
	}
	return nil
}

// ScheduledJob is the non-secret API representation of one HA scheduled job.
// Internal fencing lease tokens are never exposed via JSON.
type ScheduledJob struct {
	ID                 uint64          `json:"id"`
	Name               string          `json:"name"`
	Description        string          `json:"description"`
	JobKind            string          `json:"jobKind"`
	CronExpr           string          `json:"cronExpr"`
	Timezone           string          `json:"timezone"`
	Enabled            bool            `json:"enabled"`
	IsGlobal           bool            `json:"isGlobal"`
	ScopeEnvironmentID *uint64         `json:"scopeEnvironmentId"`
	ScopeOwnerID       *uint64         `json:"scopeOwnerId"`
	OwningTeamID       *uint64         `json:"owningTeamId"`
	EnvironmentName    *string         `json:"environmentName,omitempty"`
	EnvironmentTier    *string         `json:"environmentTier,omitempty"`
	TeamName           *string         `json:"teamName,omitempty"`
	ConfigJSON         json.RawMessage `json:"configJson"`
	Status             string          `json:"status"`
	NextRunAt          time.Time       `json:"nextRunAt"`
	LastRunID          *uint64         `json:"lastRunId"`
	LastRunAt          *time.Time      `json:"lastRunAt"`
	LastRunStatus      *string         `json:"lastRunStatus"`
	LastRunDurationMs  *uint32         `json:"lastRunDurationMs"`
	LastError          *string         `json:"lastError"`
	LastRunSummaryJSON json.RawMessage `json:"-"`
	Version            uint64          `json:"version"`
	CreatedByUserID    uint64          `json:"createdByUserId"`
	UpdatedByUserID    *uint64         `json:"updatedByUserId"`
	CreatedAt          time.Time       `json:"createdAt"`
	UpdatedAt          time.Time       `json:"updatedAt"`
}

// ScheduledJobCreateRequest defines POST /ops/schedules input.
type ScheduledJobCreateRequest struct {
	Name               string          `json:"name"`
	Description        string          `json:"description,omitempty"`
	JobKind            string          `json:"jobKind"`
	CronExpr           string          `json:"cronExpr"`
	Timezone           string          `json:"timezone,omitempty"`
	Enabled            *bool           `json:"enabled,omitempty"`
	IsGlobal           bool            `json:"isGlobal,omitempty"`
	ScopeEnvironmentID *uint64         `json:"scopeEnvironmentId,omitempty"`
	ScopeOwnerID       *uint64         `json:"scopeOwnerId,omitempty"`
	OwningTeamID       *uint64         `json:"owningTeamId,omitempty"`
	ConfigJSON         json.RawMessage `json:"configJson,omitempty"`
}

// ScheduledJobPatchRequest defines PATCH /ops/schedules/{id} input.
// JobKind and scope bindings are immutable after creation (ADR-4).
type ScheduledJobPatchRequest struct {
	Version     uint64          `json:"version"`
	Name        *string         `json:"name,omitempty"`
	Description *string         `json:"description,omitempty"`
	CronExpr    *string         `json:"cronExpr,omitempty"`
	Timezone    *string         `json:"timezone,omitempty"`
	Enabled     *bool           `json:"enabled,omitempty"`
	ConfigJSON  json.RawMessage `json:"configJson,omitempty"`
}

// ScheduledJobListQuery filters GET /ops/schedules.
type ScheduledJobListQuery struct {
	JobKind  string
	Enabled  *bool
	Page     int
	PageSize int
}

// ScheduledJobListResponse wraps paginated scheduled jobs.
type ScheduledJobListResponse struct {
	Items    []ScheduledJob `json:"items"`
	PageInfo PageInfo       `json:"pageInfo"`
}

// ScheduledJobRun records one bounded execution attempt of a scheduled job.
type ScheduledJobRun struct {
	ID                uint64          `json:"id"`
	JobID             uint64          `json:"jobId"`
	JobKind           string          `json:"jobKind"`
	TriggerSource     string          `json:"triggerSource"`
	TriggeredByUserID *uint64         `json:"triggeredByUserId"`
	ReplicaID         string          `json:"replicaId"`
	Status            string          `json:"status"`
	StartedAt         time.Time       `json:"startedAt"`
	CompletedAt       *time.Time      `json:"completedAt"`
	DurationMs        *uint32         `json:"durationMs"`
	SummaryJSON       json.RawMessage `json:"summaryJson"`
	ErrorCode         *string         `json:"errorCode"`
	ErrorSummary      *string         `json:"errorSummary"`
}

// ScheduledJobRunListQuery filters GET /ops/schedules/{id}/runs.
type ScheduledJobRunListQuery struct {
	Page     int
	PageSize int
}

// ScheduledJobRunListResponse wraps paginated job execution history.
type ScheduledJobRunListResponse struct {
	Items    []ScheduledJobRun `json:"items"`
	PageInfo PageInfo          `json:"pageInfo"`
}

// ScheduledJobTriggerResponse reports POST /ops/schedules/{id}/trigger queueing.
type ScheduledJobTriggerResponse struct {
	JobID       uint64    `json:"jobId"`
	Queued      bool      `json:"queued"`
	ClaimableAt time.Time `json:"claimableAt"`
}

// ClaimedScheduledJob is the internal HA-leased work packet returned by Phase 1
// FOR UPDATE SKIP LOCKED claim transactions.
type ClaimedScheduledJob struct {
	Job              ScheduledJob
	RunID            uint64
	LeaseToken       string
	TriggerSource    string
	ClaimedAtDBNow   time.Time
	ReclaimedPriorID *uint64
}
