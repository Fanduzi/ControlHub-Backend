package service

import (
	"context"
	"errors"
	"time"

	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

// Controlled v1.8.0 Database Diagnostics & Remediation service sentinels.
var (
	ErrDBDiagCredentialNotFound       = errors.New("database diagnostic credential not found")
	ErrDBDiagCredentialConflict       = errors.New("database diagnostic credential conflict")
	ErrDBDiagCredentialInUse          = errors.New("database diagnostic credential is referenced by one or more targets")
	ErrDBDiagCredentialOverprivileged = errors.New("database diagnostic credential exceeds least-privilege policy")
	ErrDBDiagTargetNotFound           = errors.New("database diagnostic target not found")
	ErrDBDiagTargetConflict           = errors.New("database diagnostic target conflict")
	ErrDBDiagTargetDrift              = errors.New("database diagnostic target binding drifted from live CMDB endpoint")
	ErrDBDiagTargetUnsupported        = errors.New("database diagnostic target is unsupported or disabled")
	ErrDBDiagUnreachable              = errors.New("database diagnostic target is unreachable")

	ErrDBRemediationStepUpRequired   = errors.New("step-up two-factor authentication is required for database remediation")
	ErrDBRemediationActionDisabled   = errors.New("database connection termination is disabled by deployment policy")
	ErrDBRemediationHandleInvalid    = errors.New("database remediation observation handle is invalid, expired, or already used")
	ErrDBRemediationNotFound         = errors.New("target database session was not found")
	ErrDBSessionChanged              = errors.New("target database session identity changed since observation")
	ErrDBRemediationForbidden        = errors.New("operator is not permitted to perform this database remediation action")
	ErrDBRemediationAlreadyFinalized = errors.New("database remediation intent was already finalized")
)

// DBDiagCredentialAAD returns the immutable Vault AEAD associated data binding
// a diagnostic credential ciphertext to its credential kind and secret ref.
func DBDiagCredentialAAD(credentialKind, secretRef string) string {
	return "db-diag-cred:" + credentialKind + ":" + secretRef
}

// DBDiagCredentialRewrapRow carries the minimal columns required for lock-free
// optimistic CAS Vault rewrap of db_diagnostic_credentials (secret table #8).
type DBDiagCredentialRewrapRow struct {
	ID             uint64
	CredentialKind string
	SecretRef      string
	DSNCiphertext  string
	KeyID          string
}

// DBDiagLiveResourceInfo holds live CMDB resource, typed profile, and
// environment metadata read during target binding, every live overview,
// remediation, and scheduled sweep auto-incident creation.
type DBDiagLiveResourceInfo struct {
	ResourceID      uint64
	ResourceName    string
	ResourceType    string
	Archived        bool
	EnvironmentID   uint64
	EnvironmentName string
	EnvironmentSlug string
	EnvironmentTier string
	OwnerID         *uint64
	OwningTeamID    *uint64
	ProfileEngine   string
	ProfileHost     string
	ProfilePort     int
}

// DBDiagTargetWithLiveState pairs a persisted db_diagnostic_targets row with
// the current CMDB resource/profile/environment snapshot and diagnostic /
// optional remediation credential records.
type DBDiagTargetWithLiveState struct {
	Target     model.DBDiagTarget
	Live       DBDiagLiveResourceInfo
	DiagCred   model.DBDiagCredentialRecord
	RemCred    *model.DBDiagCredentialRecord
	OutOfScope bool
}

// DBDiagOverviewSnapshotWrite carries one sanitized snapshot observation to be
// serialized per target binding in a short control-plane transaction AFTER
// remote collection completes.
type DBDiagOverviewSnapshotWrite struct {
	ResourceID           uint64
	ExpectedGeneration   uint64
	Engine               string
	ServerFlavor         string
	CapturedAt           time.Time
	Status               string
	ActiveSessions       *uint64
	BlockedSessions      *uint64
	MaxLockWaitMs        *uint64
	MaxTrxAgeSec         *uint64
	ReplicationLagMs     *int64
	DeadlockTotal        *uint64
	DeadlockMeasuredAt   *time.Time
	DeadlockStatsResetAt *time.Time
	PGXIDFreezeRatioPct  *float64
	PGInactiveSlotCount  *uint64
	SummaryJSON          string
	ErrorCode            *string
	// FinalizeWithDelta recomputes (status, summaryJSON) once the serialized
	// deadlock delta is resolved under the target row lock.
	FinalizeWithDelta func(delta *uint64) (status string, summaryJSON string)
}

// DBDiagOverviewSnapshotWriteResult reports the outcome of a generation-guarded
// transactional snapshot write.
type DBDiagOverviewSnapshotWriteResult struct {
	ID            uint64
	Persisted     bool
	StaleBinding  bool
	Status        string
	DeadlockDelta *uint64
}

// DBDiagCollector defines the pure-Go multi-engine database probe, overview,
// and direct remediation executor seam.
type DBDiagCollector interface {
	ProbeCredential(ctx context.Context, engine, rawDSN, credKind string, policy dbdiag.DSNPolicy) (dbdiag.ProbeResult, error)
	CollectOverview(ctx context.Context, engine, rawDSN string, policy dbdiag.DSNPolicy, pin dbdiag.TargetPin, thresholds model.DBDiagThresholds, opts dbdiag.CollectOptions) (dbdiag.OverviewResult, error)
	ExecuteRemediation(ctx context.Context, rawDSN string, policy dbdiag.DSNPolicy, pin dbdiag.TargetPin, in dbdiag.RemediationInput) (dbdiag.RemediationOutcome, error)
}

// DBDiagStepUpVerifier verifies single-use RFC 6238 step-up TOTP codes for
// governed database remediation actions.
type DBDiagStepUpVerifier interface {
	VerifyStepUpTOTP(ctx context.Context, userID uint64, code string) (string, error)
	IsUserMFAEnabled(ctx context.Context, userID uint64) (bool, error)
}

// DBDiagMetricsObserver records bounded low-cardinality Prometheus metrics for
// live/scheduled database diagnostic polls and governed remediations.
type DBDiagMetricsObserver interface {
	RecordDBDiagPoll(engine, outcome string, duration time.Duration)
	RecordDBRemediation(engine, actionKind, outcome string)
	RecordDBRemediationFinalizationFailure(engine, phase string)
}

// DBRemediationCommitInput carries the Phase 1 intent ledger parameters.
type DBRemediationCommitInput struct {
	ActorUserID             uint64
	IdempotencyKey          string
	ResourceID              uint64
	ExpectedGeneration      uint64
	ExpectedTargetVersion   uint64
	ScopeEnvironmentID      *uint64
	ScopeOwnerID            *uint64
	OwningTeamID            *uint64
	Engine                  string
	ActionKind              string
	TargetSessionRef        string
	ObservationHandleSHA256 string
	FingerprintJSON         string
	Reason                  string
	StepUpProofRef          string
	LinkedIncidentID        *uint64
	Now                     time.Time
}

// DBRemediationFinalizeInput carries the Phase 3 durable finalization,
// audit_events, and ops_event_outbox parameters.
type DBRemediationFinalizeInput struct {
	ActionID       uint64
	ActorUserID    uint64
	ResourceID     uint64
	OwningTeamID   *uint64
	Engine         string
	ActionKind     string
	Status         string
	OutcomeCode    string
	OutcomeSummary string
	Now            time.Time
}

// DBRemediationRepository defines durable Phase 1/Phase 3 persistence for
// governed database session remediation actions.
type DBRemediationRepository interface {
	GetRemediationByActorIdempotency(ctx context.Context, actorUserID uint64, idempotencyKey string) (*model.DBRemediationAction, error)
	// CommitRemediationIntent returns (action, created=true, nil) ONLY to the
	// single caller that inserted the durable intent_committed row and owns
	// Phase 2 dispatch. Duplicate (actor_user_id, idempotency_key) collisions
	// return (existing, created=false, nil) without authorizing a second signal.
	CommitRemediationIntent(ctx context.Context, in DBRemediationCommitInput) (model.DBRemediationAction, bool, error)
	FinalizeRemediationWithAuditAndOutbox(ctx context.Context, in DBRemediationFinalizeInput) (model.DBRemediationAction, error)
	ListRemediations(ctx context.Context, resourceID, targetGeneration uint64, page, pageSize int) ([]model.DBRemediationAction, int, error)
}

// DBDiagSweepTarget identifies one enabled diagnostic target eligible for a
// scheduled sweep ordered fairly by oldest/never-captured snapshot first.
type DBDiagSweepTarget struct {
	ResourceID       uint64
	TargetGeneration uint64
	Engine           string
	LastCapturedAt   *time.Time
}

// DBDiagIncidentSignal represents one measured critical database diagnostic
// threshold crossing eligible for deduplicated internal auto-incident creation.
type DBDiagIncidentSignal struct {
	ResourceID            uint64
	ExpectedGeneration    uint64
	ExpectedTargetVersion uint64
	ResourceName          string
	Engine                string
	Category              string
	Severity              string
	Summary               string
	EnvironmentID         uint64
	EnvironmentSlug       string
	OwnerID               *uint64
	OwningTeamID          *uint64
}

// DBDiagSweepRepository defines cursor-ordered target selection, bounded
// scoped snapshot retention pruning, and deduplicated auto-incident persistence
// for HA sweeps.
type DBDiagSweepRepository interface {
	ListSweepTargets(ctx context.Context, afterResourceID uint64, limit int) ([]DBDiagSweepTarget, error)
	GetLastSweepCursor(ctx context.Context, jobID uint64) (uint64, error)
	PruneOldSnapshots(ctx context.Context, cutoff time.Time, batchLimit int) (int64, error)
	UpsertDBDiagAutoIncident(ctx context.Context, sig DBDiagIncidentSignal, now time.Time) (incidentID uint64, created bool, err error)
}

// DBDiagnosticsRepository defines durable persistence for database diagnostic
// credentials, targets, and generation-scoped snapshots.
type DBDiagnosticsRepository interface {
	ListCredentials(ctx context.Context) ([]model.DBDiagCredential, error)
	GetCredentialByID(ctx context.Context, id uint64) (*model.DBDiagCredentialRecord, error)
	CreateCredentialWithAudit(ctx context.Context, actorUserID uint64, rec model.DBDiagCredentialRecord, now time.Time) (model.DBDiagCredential, error)
	UpdateCredentialWithAudit(ctx context.Context, actorUserID, id uint64, name string, newCiphertext, newKeyID *string, loadedVersion uint64, expectedVersion *uint64, now time.Time) (model.DBDiagCredential, error)
	DeleteCredentialWithAudit(ctx context.Context, actorUserID, id uint64) error
	RecordCredentialTestWithAudit(ctx context.Context, actorUserID, id, expectedVersion uint64, flavor, version string, caps *model.DBDiagCapabilities, reachable, overprivileged bool, now time.Time) error

	GetLiveResourceInfo(ctx context.Context, resourceID uint64) (*DBDiagLiveResourceInfo, error)
	ListTargets(ctx context.Context) ([]model.DBDiagTarget, error)
	GetTargetByID(ctx context.Context, id uint64) (*model.DBDiagTarget, error)
	GetTargetWithLiveStateByResourceID(ctx context.Context, resourceID uint64) (*DBDiagTargetWithLiveState, error)
	CreateTargetWithAudit(ctx context.Context, actorUserID uint64, rec model.DBDiagTarget, now time.Time) (model.DBDiagTarget, error)
	UpdateTargetWithAudit(ctx context.Context, actorUserID uint64, rec model.DBDiagTarget, bumpGeneration bool, loadedVersion uint64, expectedVersion *uint64, now time.Time) (model.DBDiagTarget, error)
	DeleteTargetWithAudit(ctx context.Context, actorUserID, id uint64) error

	RecordOverviewSnapshot(ctx context.Context, snap DBDiagOverviewSnapshotWrite) (DBDiagOverviewSnapshotWriteResult, error)
	ListSnapshots(ctx context.Context, resourceID, targetGeneration uint64, page, pageSize int) ([]model.DBDiagSnapshotRecord, int, error)
}

// DBSlowQueryCollector is optionally implemented by DBDiagCollector (and always
// by dbdiag.MultiEngineCollector) to run focused Top SQL digest probes.
type DBSlowQueryCollector interface {
	CollectSlowQueries(
		ctx context.Context,
		engine, rawDSN string,
		policy dbdiag.DSNPolicy,
		pin dbdiag.TargetPin,
		opts dbdiag.SlowQueryCollectOptions,
	) (dbdiag.SlowQueryCollectResult, error)
}

// DBPGMaintenanceAdvisorCollector is optionally implemented by DBDiagCollector
// (and always by dbdiag.MultiEngineCollector) to run read-only PostgreSQL
// table bloat, autovacuum, unused index, and sequential-scan hotspot probes.
type DBPGMaintenanceAdvisorCollector interface {
	CollectPGMaintenanceAdvisor(
		ctx context.Context,
		rawDSN string,
		policy dbdiag.DSNPolicy,
		pin dbdiag.TargetPin,
	) (dbdiag.PGMaintenanceAdvisorResult, error)
}

// DBSlowQueryDigestKey uniquely identifies one digest within a target generation.
type DBSlowQueryDigestKey struct {
	SchemaName string
	Digest     string
}

// DBSlowQueryDelta carries reset-safe non-negative deltas for one digest entry.
type DBSlowQueryDelta struct {
	DeltaCountStar       *uint64
	DeltaTotalLatencyMs  *float64
	DeltaRowsExamined    *uint64
	DeltaFullScanCount   *uint64
	CounterResetDetected bool
}

// DBSlowQuerySnapshotBatchResult returns persisted state and per-digest deltas.
type DBSlowQuerySnapshotBatchResult struct {
	Persisted bool
	Deltas    map[DBSlowQueryDigestKey]DBSlowQueryDelta
}

// DBSlowQueryRepository defines generation-isolated persistence and trend reads
// for db_slow_query_snapshots.
type DBSlowQueryRepository interface {
	RecordSlowQuerySnapshotBatch(
		ctx context.Context,
		resourceID, expectedGeneration uint64,
		engine string,
		capturedAt time.Time,
		items []model.DBDiagSlowDigestItem,
	) (DBSlowQuerySnapshotBatchResult, error)
	GetLatestSlowQueryCounters(
		ctx context.Context,
		resourceID, targetGeneration uint64,
		atOrBefore time.Time,
		keys []DBSlowQueryDigestKey,
	) (map[DBSlowQueryDigestKey]model.DBDiagSlowDigestItem, error)
	ListSlowQueryTrends(
		ctx context.Context,
		resourceID, targetGeneration uint64,
		since time.Time,
		digestFilter, schemaFilter string,
	) ([]model.DBSlowQueryTrendPoint, error)
	PruneOldSlowQuerySnapshots(ctx context.Context, cutoff time.Time, batchLimit int) (int64, error)
}
