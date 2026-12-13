package service

import (
	"context"
	"errors"
	"time"

	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

// Controlled v1.8.0 Wave 1 Database Diagnostics service sentinels.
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
// environment metadata read during target binding and every live overview.
type DBDiagLiveResourceInfo struct {
	ResourceID      uint64
	ResourceName    string
	ResourceType    string
	Archived        bool
	EnvironmentID   uint64
	EnvironmentName string
	EnvironmentTier string
	OwnerID         *uint64
	ProfileEngine   string
	ProfileHost     string
	ProfilePort     int
}

// DBDiagTargetWithLiveState pairs a persisted db_diagnostic_targets row with
// the current CMDB resource/profile/environment snapshot and diagnostic
// credential record.
type DBDiagTargetWithLiveState struct {
	Target     model.DBDiagTarget
	Live       DBDiagLiveResourceInfo
	DiagCred   model.DBDiagCredentialRecord
	OutOfScope bool
}

// DBDiagOverviewSnapshotWrite carries one sanitized snapshot observation to be
// serialized per target binding in a short control-plane transaction AFTER
// remote collection completes.
type DBDiagOverviewSnapshotWrite struct {
	ResourceID          uint64
	ExpectedGeneration  uint64
	Engine              string
	ServerFlavor        string
	CapturedAt          time.Time
	Status              string
	ActiveSessions      *uint64
	BlockedSessions     *uint64
	MaxLockWaitMs       *uint64
	MaxTrxAgeSec        *uint64
	ReplicationLagMs    *int64
	DeadlockTotal       *uint64
	DeadlockMeasuredAt  *time.Time
	PGXIDFreezeRatioPct *float64
	PGInactiveSlotCount *uint64
	SummaryJSON         string
	ErrorCode           *string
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

// DBDiagCollector defines the pure-Go database probe/overview collector seam.
type DBDiagCollector interface {
	ProbeCredential(ctx context.Context, rawDSN, credKind string, policy dbdiag.DSNPolicy) (dbdiag.ProbeResult, error)
	CollectOverview(ctx context.Context, rawDSN string, policy dbdiag.DSNPolicy, pin dbdiag.TargetPin, thresholds model.DBDiagThresholds) (dbdiag.OverviewResult, error)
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
