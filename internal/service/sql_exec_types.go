package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// Controlled service error sentinels for v1.9.0 Wave 1 Managed SQL Execution Engine.
var (
	ErrDBExecCredentialNotFound        = errors.New("database execution credential not found")
	ErrDBExecCredentialConflict        = errors.New("database execution credential conflict")
	ErrDBExecCredentialInUse           = errors.New("database execution credential is referenced by existing execution plans or executions")
	ErrDBExecCredentialUnreachable     = errors.New("database execution credential target is unreachable")
	ErrChangeManagedSQLUseExecutionAPI = errors.New("managed SQL changes must be started and completed via the SQL execution API")
	ErrSQLExecPlanNotFound             = errors.New("SQL execution plan not found")
	ErrSQLExecPlanRejected             = errors.New("SQL execution plan rejected by safety policy")
	ErrSQLExecPlanMismatch             = errors.New("SQL execution plan, precheck, credential policy, or target endpoint no longer matches")
	ErrSQLExecNotFound                 = errors.New("SQL execution not found")
	ErrSQLExecInvalidState             = errors.New("SQL execution is not in a valid state for this operation")
	ErrSQLExecTargetBusy               = errors.New("another active or unreconciled SQL execution holds the target database lock")
	ErrSQLExecStepUpRequired           = errors.New("fresh TOTP step-up verification is required for production SQL execution")
	ErrSQLExecDDLAlgorithmUnsupported  = errors.New("requested online DDL algorithm is not supported by target server")
	ErrSQLExecLagTimeout               = errors.New("replica lag hold timeout exceeded")
	ErrSQLExecRollbackUnavailable      = errors.New("SQL rollback is unavailable or expired")
	ErrSQLExecCommitAmbiguous          = errors.New("SQL execution or rollback commit outcome is ambiguous and requires manual reconciliation")
	ErrDBDDLRunnerNotFound             = errors.New("database DDL runner not found")
	ErrDBDDLRunnerConflict             = errors.New("database DDL runner conflict")
	ErrDBDDLRunnerInUse                = errors.New("database DDL runner is referenced by existing SQL executions")
	ErrDDLRunnerUnauthorized           = errors.New("DDL runner authentication failed")
	ErrDDLRunnerDigestMismatch         = errors.New("DDL runner image digest does not match pinned image digest")
)

// SQLExecMetricsObserver records zero-DB-scrape in-process Prometheus telemetry
// for v1.9.0 Managed SQL Change Execution and pull-mode DDL runners.
type SQLExecMetricsObserver interface {
	RecordSQLExecAdmitted(engine, executionMode, environmentTier string)
	RecordSQLExecCompleted(engine, executionMode, outcome string, duration time.Duration)
	RecordSQLExecCutover(outcome string)
	RecordSQLExecRollback(engine, outcome string)
	RecordSQLExecReconcile(finalOutcome string)
	RecordDDLRunnerHeartbeat(outcome string)
	RecordDDLRunnerClaim(jobKind, outcome string)
}

// DBExecCredentialAAD returns the immutable Vault AES-256-GCM AAD binding for
// db_execution_credentials.dsn_ciphertext (strictly isolated from query and diag AADs).
func DBExecCredentialAAD(secretRef string) string {
	return "db-exec-cred:" + secretRef
}

// DBExecCredentialRewrapRow carries the minimal fields needed for lock-free
// optimistic CAS Vault rewrap of db_execution_credentials (secret table #9).
type DBExecCredentialRewrapRow struct {
	ID            uint64
	SecretRef     string
	DSNCiphertext string
	KeyID         string
}

// DBExecLiveResourceInfo holds live CMDB metadata for a bound database_instance CI.
type DBExecLiveResourceInfo struct {
	ResourceID      uint64
	ResourceName    string
	ResourceType    string
	Archived        bool
	EnvironmentID   uint64
	EnvironmentName string
	EnvironmentTier string
	OwnerID         *uint64
	OwningTeamID    *uint64
	ProfileEngine   string
	ProfileHost     string
	ProfilePort     int
}

// DBExecCredentialRepository persists Vault-sealed db_execution_credentials.
type DBExecCredentialRepository interface {
	ListCredentials(ctx context.Context) ([]model.DBExecCredential, error)
	ListScopedEnabledCredentials(ctx context.Context, resourceID *uint64) ([]model.DBExecCredentialSummary, error)
	GetCredentialByID(ctx context.Context, id uint64) (*model.DBExecCredentialRecord, error)
	GetLiveResourceInfo(ctx context.Context, resourceID uint64) (*DBExecLiveResourceInfo, error)
	CreateCredentialWithAudit(ctx context.Context, actorUserID uint64, rec model.DBExecCredentialRecord, now time.Time) (model.DBExecCredential, error)
	UpdateCredentialWithAudit(ctx context.Context, actorUserID, id uint64, update DBExecCredentialUpdateInput) (model.DBExecCredential, error)
	DeleteCredentialWithAudit(ctx context.Context, actorUserID, id uint64) error
	RecordCredentialTestAudit(ctx context.Context, actorUserID, credID, resourceID uint64, flavor, version string, reachable bool) error
}

// DBExecCredentialUpdateInput carries validated update fields for UpdateCredentialWithAudit.
type DBExecCredentialUpdateInput struct {
	Name                string
	BoundHost           string
	BoundPort           int
	AllowedDatabases    []string
	AllowedModes        []string
	MaxDMLRowsPerChange uint32
	Enabled             bool
	NewCiphertext       *string
	NewKeyID            *string
	PolicyChanged       bool
	LoadedVersion       uint64
	ExpectedVersion     *uint64
	Now                 time.Time
}

// SQLExecPlanCompileParent carries scoped parent change + source precheck state
// loaded read-only prior to live target table inspection and DeltaScope HTTP audit.
type SQLExecPlanCompileParent struct {
	ChangeID           uint64
	ChangeType         string
	ChangeStatus       string
	ChangeSpecSHA256   string
	ChangeResourceID   *uint64
	ScopeEnvironmentID *uint64
	ScopeOwnerID       *uint64
	EnvironmentTier    *string
	Precheck           *model.ChangeSQLPrecheck
}

// SQLExecPlanSaveInput holds immutable compiled plan fields persisted atomically.
type SQLExecPlanSaveInput struct {
	ExpectedChangeSpecSHA256    string
	PrecheckID                  uint64 // 0 when AutoPrecheck != nil
	AutoPrecheck                *AttachSQLPrecheckInput
	OriginalSQLSHA256           string
	PhysicalEngine              string
	ServerFlavor                string
	EngineVersion               string
	TargetResourceID            uint64
	TargetEnvironmentTier       string
	DatabaseName                string
	SchemaName                  string
	ExecCredentialID            uint64
	ExecCredentialPolicyVersion uint64
	ExecutionMode               string
	RenderedSteps               []model.SQLExecPlanStep
	Bounds                      model.SQLExecPlanBounds
	ExternalAudit               *model.SQLExecExternalAudit
	Now                         time.Time
}

// SQLExecPlanRepository persists immutable change_sql_execution_plans rows.
type SQLExecPlanRepository interface {
	GetPlanCompileParent(ctx context.Context, changeID uint64, explicitPrecheckID *uint64) (SQLExecPlanCompileParent, error)
	ValidatePlanTargetBinding(ctx context.Context, parent SQLExecPlanCompileParent, targetResourceID uint64) error
	ListExecutionPlans(ctx context.Context, changeID uint64, page, pageSize int) ([]model.ChangeSQLExecutionPlan, int, *string, error)
	SaveExecutionPlanWithAudit(ctx context.Context, actor AuthenticatedUser, changeID uint64, in SQLExecPlanSaveInput) (model.ChangeSQLExecutionPlan, error)
}

// SQLExecAdmitPreflight carries scoped non-locking admission metadata so the
// service can evaluate production Step-Up TOTP requirements before burning a
// single-use TOTP step on malformed or out-of-scope requests.
type SQLExecAdmitPreflight struct {
	ChangeID                      uint64
	ChangeStatus                  string
	ExecutionKind                 string
	ParentEnvironmentTier         *string
	ApprovedPlanID                *uint64
	ApprovedPlanSHA256            string
	TargetEnvironmentTier         string
	ExecutionStatus               string
	RolloutStageTouchesProduction bool
}

// SQLExecClaimedRun describes one execution row atomically leased by a worker.
type SQLExecClaimedRun struct {
	ExecutionID                 uint64
	ExecutionKey                string
	ChangeRequestID             uint64
	PlanID                      uint64
	TargetResourceID            uint64
	ExecCredentialID            uint64
	ExecCredentialPolicyVersion uint64
	Engine                      string
	ExecutionMode               string
	LeaseToken                  string
	AttemptEpoch                uint64
}

// SQLExecDispatchContext holds all live control-plane facts loaded by the
// worker immediately prior to opening the isolated target write connection.
type SQLExecDispatchContext struct {
	Execution             model.ChangeSQLExecution
	Change                model.ChangeRequest
	ChangeSpecValid       bool
	Plan                  model.ChangeSQLExecutionPlan
	Credential            model.DBExecCredentialRecord
	LiveResource          DBExecLiveResourceInfo
	BlockingFreezes       []model.GovernanceWindow
	OpaqueCursor          string
	ActiveGhostExecutions []ActiveGhostExecutionRef
}

// SQLExecControlPollResult holds live operator control signal, freeze posture,
// and lease ownership polled by a running worker between batches or DDL retries.
type SQLExecControlPollResult struct {
	SignalSeq     uint64
	ControlSignal string
	Params        *model.SQLExecControlParams
	FreezeActive  bool
	LeaseLost     bool
}

// SQLExecProgressInput updates live progress and throttle/cursor telemetry under lease fencing.
type SQLExecProgressInput struct {
	ExecutionID        uint64
	LeaseToken         string
	AttemptEpoch       uint64
	CurrentBatch       uint32
	RowsMatched        uint64
	RowsAffected       uint64
	ProgressPercent    float64
	AckedSignalSeq     uint64
	ExternalJobRef     string
	OpaqueCursor       string
	ThrottleStateJSON  json.RawMessage
	RecoveryCoordsJSON json.RawMessage
}

// SQLExecStepUpdateInput updates one step ordinal row during multi-step execution.
type SQLExecStepUpdateInput struct {
	ExecutionID   uint64
	StepOrdinal   int
	Status        string
	RowsMatched   uint64
	RowsAffected  uint64
	TelemetryJSON json.RawMessage
	ErrorCode     string
	ErrorSummary  string
}

// SQLExecRollbackContext carries live verified state needed for governed
// PostgreSQL target-local CAS rollback outside the control-plane TX.
type SQLExecRollbackContext struct {
	Change                model.ChangeRequest
	Execution             model.ChangeSQLExecution
	Plan                  model.ChangeSQLExecutionPlan
	Credential            model.DBExecCredentialRecord
	LiveResource          DBExecLiveResourceInfo
	ParentEnvironmentTier *string
	TargetEnvironmentTier string
	BlockingFreezes       []model.GovernanceWindow
}

// SQLExecRollbackLock holds the acquired lock-holding rollback lease and live
// verified execution/plan/credential metadata before touching PostgreSQL.
type SQLExecRollbackLock struct {
	ExecutionID     uint64
	ChangeRequestID uint64
	ExecutionKey    string
	PreviousStatus  string
	LeaseToken      string
	AttemptEpoch    uint64
	StepOrdinal     int
	Plan            model.ChangeSQLExecutionPlan
	Credential      model.DBExecCredentialRecord
	RecoveryCoords  model.SQLExecRecoveryCoords
}

// SQLExecRollbackFinalizeInput settles a lease-fenced PostgreSQL local rollback outcome atomically.
type SQLExecRollbackFinalizeInput struct {
	ExecutionID     uint64
	ChangeRequestID uint64
	LeaseToken      string
	AttemptEpoch    uint64
	StepOrdinal     int
	PreviousStatus  string
	Outcome         string // succeeded, failed, unknown
	Telemetry       model.SQLExecRollbackTelemetry
	ErrorCode       string
	ErrorSummary    string
	Reason          string
	StepUpProofRef  string
	Now             time.Time
}

// SQLExecFinalizeInput carries the worker's lease-fenced outcome update.
type SQLExecFinalizeInput struct {
	ExecutionID        uint64
	ChangeRequestID    uint64
	LeaseToken         string
	AttemptEpoch       uint64
	Outcome            string // succeeded, failed, unknown, paused, cancelled
	RowsMatched        uint64
	RowsAffected       uint64
	BatchCount         uint32
	AckedSignalSeq     uint64
	ExternalJobRef     string
	OpaqueCursor       string
	RecoveryCoordsJSON json.RawMessage
	ThrottleStateJSON  json.RawMessage
	TelemetryJSON      json.RawMessage
	StepResults        []SQLExecStepUpdateInput
	ErrorCode          string
	ErrorSummary       string
	Now                time.Time
}

// SQLExecRepository persists managed SQL execution admission, HA worker leasing,
// progress/control signals, finalization, expired-lease unknown sweeps,
// PostgreSQL local rollback, and admin reconciliation.
type SQLExecRepository interface {
	GetAdmitPreflight(ctx context.Context, changeID uint64) (SQLExecAdmitPreflight, error)
	GetExecutionByChangeID(ctx context.Context, changeID uint64) (model.ChangeSQLExecution, *string, string, error)
	AdmitExecutionWithAudit(ctx context.Context, actor AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionAdmitRequest, stepUpProofRef string) (model.ChangeSQLExecution, error)
	ReconcileUnknownExecutionWithAudit(ctx context.Context, actor AuthenticatedUser, changeID uint64, finalOutcome, note, stepUpProofRef string) (model.ChangeSQLExecution, error)
	ControlExecutionWithAudit(ctx context.Context, actor AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionControlRequest) (model.ChangeSQLExecution, error)
	GetRollbackContext(ctx context.Context, changeID uint64) (*SQLExecRollbackContext, error)
	BeginRollbackWithAudit(ctx context.Context, actor AuthenticatedUser, changeID uint64, reason, stepUpProofRef string, leaseTTL time.Duration) (*SQLExecRollbackLock, error)
	FinalizeRollbackWithAudit(ctx context.Context, actor AuthenticatedUser, in SQLExecRollbackFinalizeInput) (model.ChangeSQLExecution, error)
	ApproveCutoverWithAudit(ctx context.Context, actor AuthenticatedUser, changeID uint64, stepUpProofRef string) (model.ChangeSQLExecution, error)
	EnqueueFlashbackPlanWithAudit(ctx context.Context, actor AuthenticatedUser, changeID uint64) (model.ChangeSQLExecutionFlashbackPlanResponse, error)
	HasActiveRunnerForTarget(ctx context.Context, resourceID, envID uint64, mode string) (bool, error)
	BeginMySQLFlashbackRollbackWithAudit(ctx context.Context, actor AuthenticatedUser, changeID uint64, expectedPlanSHA, reason, stepUpProofRef string) (model.ChangeSQLExecution, error)

	ClaimNextQueuedExecution(ctx context.Context, workerID string, leaseTTL time.Duration) (*SQLExecClaimedRun, error)
	LoadDispatchContext(ctx context.Context, execID uint64) (*SQLExecDispatchContext, error)
	RenewExecutionLease(ctx context.Context, execID uint64, leaseToken string, attemptEpoch uint64, leaseTTL time.Duration) (bool, error)
	PollExecutionControlAndFreeze(ctx context.Context, execID uint64, leaseToken string, attemptEpoch uint64) (SQLExecControlPollResult, error)
	UpdateExecutionProgress(ctx context.Context, in SQLExecProgressInput) error
	UpdateStepStatus(ctx context.Context, in SQLExecStepUpdateInput) error
	ListActiveGhostExecutionsForTarget(ctx context.Context, targetResourceID uint64) ([]ActiveGhostExecutionRef, error)
	FinalizeExecutionWithAudit(ctx context.Context, in SQLExecFinalizeInput) error
	SweepExpiredRunningExecutions(ctx context.Context) (int, error)
}

// DBDDLRunnerUpdateInput carries validated update fields for UpdateRunnerWithAudit.
type DBDDLRunnerUpdateInput struct {
	Status             string
	AllowedResourceIDs []uint64
	AllowedModes       []string
	PinnedImageDigest  string
	LoadedVersion      uint64
	ExpectedVersion    *uint64
	Now                time.Time
}

// DDLRunnerClaimedRow carries control-plane facts claimed by an authorized pull-mode
// runner BEFORE Vault DSN unsealing in DBDDLRunnerService.
type DDLRunnerClaimedRow struct {
	JobKind                     string
	ExecutionID                 uint64
	ExecutionKey                string
	ChangeRequestID             uint64
	LeaseToken                  string
	AttemptEpoch                uint64
	LeaseExpiresAt              time.Time
	TargetResourceID            uint64
	TargetEnvironmentTier       string
	Engine                      string
	ServerFlavor                string
	DatabaseName                string
	SchemaName                  string
	TableName                   string
	TargetHost                  string
	TargetPort                  int
	CredentialSecretRef         string
	CredentialDSNCiphertext     string
	Step                        model.SQLExecPlanStep
	Bounds                      model.SQLExecPlanBounds
	RecoveryCoords              *model.SQLExecRecoveryCoords
	ExpectedFlashbackPlanSHA256 string
	BinlogServerConfigJSON      json.RawMessage
	SignalSeq                   uint64
	ControlSignal               string
}

// DBDDLRunnerRepository persists pull-based db_ddl_runners and lease-fenced runner protocol transitions.
type DBDDLRunnerRepository interface {
	ListRunners(ctx context.Context) ([]model.DBDDLRunner, error)
	GetRunnerByID(ctx context.Context, id uint64) (*model.DBDDLRunnerRecord, error)
	VerifyRunnerScopeAndResources(ctx context.Context, scopeEnvID *uint64, resourceIDs []uint64) error
	CreateRunnerWithAudit(ctx context.Context, actorUserID uint64, rec model.DBDDLRunnerRecord, now time.Time) (model.DBDDLRunner, error)
	UpdateRunnerWithAudit(ctx context.Context, actorUserID, id uint64, in DBDDLRunnerUpdateInput) (model.DBDDLRunner, error)
	RotateRunnerTokenWithAudit(ctx context.Context, actorUserID, id uint64, newTokenHash string, graceMinutes int, now time.Time) (model.DBDDLRunner, *time.Time, error)
	DeleteRunnerWithAudit(ctx context.Context, actorUserID, id uint64) error

	AuthenticateRunnerTokenHash(ctx context.Context, tokenHash string) (*model.DBDDLRunnerRecord, error)
	RecordRunnerHeartbeat(ctx context.Context, runnerID uint64, toolVersionsJSON json.RawMessage) (model.DDLRunnerHeartbeatResponse, error)
	ClaimNextRunnerJob(ctx context.Context, runner model.DBDDLRunner, leaseTTL time.Duration) (*DDLRunnerClaimedRow, error)
	RenewRunnerLeaseAndPoll(ctx context.Context, runnerID, execID uint64, req model.DDLRunnerLeaseRequest, leaseTTL time.Duration) (model.DDLRunnerLeaseResponse, error)
	CompleteRunnerJobWithAudit(ctx context.Context, runnerID, execID uint64, req model.DDLRunnerCompleteRequest) (model.DDLRunnerCompleteResponse, error)
}
