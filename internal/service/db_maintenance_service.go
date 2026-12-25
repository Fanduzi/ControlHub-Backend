package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqlexec"
)

// ActiveGhostExecutionRef identifies an active or unreconciled ControlHub
// mysql_ghost execution across a database cluster component.
type ActiveGhostExecutionRef struct {
	ExecutionKey string
	DatabaseName string
	TableName    string
}

// DBMaintenanceRepository supplies cluster lock reads, cluster scope resolution,
// and active cluster-wide mysql_ghost execution lookup.
type DBMaintenanceRepository interface {
	GetScopedDatabaseResourceInfo(ctx context.Context, resourceID uint64) (*DBExecLiveResourceInfo, error)
	GetClusterMaintenanceLockStatus(ctx context.Context, resourceID uint64) (model.DBClusterMaintenanceLockResponse, error)
	ResolveClusterMaintenanceScope(ctx context.Context, resourceID uint64) (clusterLockKey string, memberResourceIDs []uint64, err error)
	ListActiveGhostExecutionsOnCluster(ctx context.Context, memberResourceIDs []uint64) ([]ActiveGhostExecutionRef, error)
}

// DBMaintenanceDiagTargetReader reads scoped db_diagnostic_targets and
// diagnostic credentials for MySQL gh-ost orphan discovery.
type DBMaintenanceDiagTargetReader interface {
	GetTargetWithLiveStateByResourceID(ctx context.Context, resourceID uint64) (*DBDiagTargetWithLiveState, error)
	GetCredentialByID(ctx context.Context, id uint64) (*model.DBDiagCredentialRecord, error)
}

type archiveValidateFunc func(ctx context.Context, in sqlexec.ArchiveValidateInput) (sqlexec.ArchiveValidationResult, error)
type ghostOrphanScanFunc func(ctx context.Context, rawDSN string, policy sqlexec.DSNPolicy, pin sqlexec.TargetPin, opts sqlexec.GhostOrphanScanOptions) ([]model.DBGhostOrphanItem, error)

// DBMaintenanceService implements v1.24.0 cluster-wide maintenance lock status,
// controlled AIMD throttled data archive estimation, and MySQL gh-ost orphan
// shadow table discovery.
type DBMaintenanceService struct {
	repo              DBMaintenanceRepository
	credRepo          DBExecCredentialRepository
	diagRepo          DBMaintenanceDiagTargetReader
	keyring           *credvault.Keyring
	sqlExecCfg        config.SQLExecConfig
	diagCfg           config.DBDiagnosticsConfig
	clock             Clock
	archiveValidateFn archiveValidateFunc
	ghostScanFn       ghostOrphanScanFunc
}

// NewDBMaintenanceService constructs a DBMaintenanceService.
func NewDBMaintenanceService(
	repo DBMaintenanceRepository,
	credRepo DBExecCredentialRepository,
	diagRepo DBMaintenanceDiagTargetReader,
	keyring *credvault.Keyring,
	sqlExecCfg config.SQLExecConfig,
	diagCfg config.DBDiagnosticsConfig,
	clock Clock,
) *DBMaintenanceService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &DBMaintenanceService{
		repo:              repo,
		credRepo:          credRepo,
		diagRepo:          diagRepo,
		keyring:           keyring,
		sqlExecCfg:        sqlExecCfg,
		diagCfg:           diagCfg,
		clock:             clock,
		archiveValidateFn: sqlexec.ValidateAndEstimateArchive,
		ghostScanFn:       sqlexec.ScanMySQLGhostOrphans,
	}
}

// WithArchiveValidator overrides live archive validation for unit tests.
func (s *DBMaintenanceService) WithArchiveValidator(fn archiveValidateFunc) *DBMaintenanceService {
	if s != nil && fn != nil {
		s.archiveValidateFn = fn
	}
	return s
}

// WithGhostOrphanScanner overrides live gh-ost orphan scanning for unit tests.
func (s *DBMaintenanceService) WithGhostOrphanScanner(fn ghostOrphanScanFunc) *DBMaintenanceService {
	if s != nil && fn != nil {
		s.ghostScanFn = fn
	}
	return s
}

// GetMaintenanceLockStatus serves GET /databases/{id}/maintenance-lock for
// authenticated operators and personally owned ops:read Machine Credentials.
func (s *DBMaintenanceService) GetMaintenanceLockStatus(
	ctx context.Context,
	resourceID uint64,
) (model.DBClusterMaintenanceLockResponse, error) {
	if resourceID == 0 {
		return model.DBClusterMaintenanceLockResponse{}, fmt.Errorf("%w: database id must be positive", ErrValidationFailed)
	}
	if s == nil || s.repo == nil {
		return model.DBClusterMaintenanceLockResponse{}, errors.New("maintenance repository is not configured")
	}

	live, err := s.repo.GetScopedDatabaseResourceInfo(ctx, resourceID)
	if err != nil {
		return model.DBClusterMaintenanceLockResponse{}, err
	}
	if live == nil || live.Archived || live.ResourceType != string(model.ResourceTypeDatabaseInstance) {
		return model.DBClusterMaintenanceLockResponse{}, ErrResourceNotFound
	}
	tier := strings.TrimSpace(live.EnvironmentTier)
	if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DBClusterMaintenanceLockResponse{}, err
	}

	resp, err := s.repo.GetClusterMaintenanceLockStatus(ctx, resourceID)
	if err != nil {
		return model.DBClusterMaintenanceLockResponse{}, err
	}
	if resp.MemberResourceIDs == nil {
		resp.MemberResourceIDs = []uint64{}
	}
	return resp, nil
}

// EstimateArchive serves POST /databases/{id}/maintenance/archive-estimate for
// non-viewer human operators (admin|editor) with live AccessScope 404 isolation,
// fail-closed production MFA, live CMDB endpoint pin verification, AST tautology
// rejection, and live read-only EXPLAIN full-scan rejection.
func (s *DBMaintenanceService) EstimateArchive(
	ctx context.Context,
	actor AuthenticatedUser,
	resourceID uint64,
	req model.DBArchiveEstimateRequest,
) (model.DBArchiveEstimateResponse, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.DBArchiveEstimateResponse{}, ErrQueryCredentialForbidden
	}
	if resourceID == 0 {
		return model.DBArchiveEstimateResponse{}, fmt.Errorf("%w: database id must be positive", ErrValidationFailed)
	}
	if req.ExecCredentialID == 0 {
		return model.DBArchiveEstimateResponse{}, fmt.Errorf("%w: execCredentialId must be positive", ErrValidationFailed)
	}
	dbName, err := model.ValidatePlainTextInput("databaseName", req.DatabaseName, 1, model.MaxSQLExecDatabaseNameLen, false)
	if err != nil {
		return model.DBArchiveEstimateResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	tableName, err := model.ValidatePlainTextInput("tableName", req.TableName, 1, model.MaxSQLExecDatabaseNameLen, false)
	if err != nil {
		return model.DBArchiveEstimateResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	var schemaName string
	if strings.TrimSpace(req.SchemaName) != "" {
		schemaName, err = model.ValidatePlainTextInput("schemaName", req.SchemaName, 1, model.MaxSQLExecDatabaseNameLen, false)
		if err != nil {
			return model.DBArchiveEstimateResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
	}
	action, err := model.ValidateArchiveAction(req.ArchiveAction)
	if err != nil {
		return model.DBArchiveEstimateResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	var archiveTargetTable string
	if strings.TrimSpace(req.ArchiveTargetTable) != "" {
		if action == model.ArchiveActionPurge {
			return model.DBArchiveEstimateResponse{}, fmt.Errorf("%w: archiveTargetTable must be omitted when archiveAction is purge", ErrValidationFailed)
		}
		archiveTargetTable, err = model.ValidatePlainTextInput("archiveTargetTable", req.ArchiveTargetTable, 1, model.MaxSQLExecDatabaseNameLen, false)
		if err != nil {
			return model.DBArchiveEstimateResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
	}
	if len(req.WherePredicate) > model.MaxArchiveWherePredicateLen {
		return model.DBArchiveEstimateResponse{}, fmt.Errorf("%w: wherePredicate exceeds maximum length", ErrValidationFailed)
	}
	if s == nil || s.repo == nil || s.credRepo == nil || s.keyring == nil {
		return model.DBArchiveEstimateResponse{}, errors.New("maintenance service dependencies are not configured")
	}

	live, err := s.repo.GetScopedDatabaseResourceInfo(ctx, resourceID)
	if err != nil {
		return model.DBArchiveEstimateResponse{}, err
	}
	if live == nil || live.Archived || live.ResourceType != string(model.ResourceTypeDatabaseInstance) {
		return model.DBArchiveEstimateResponse{}, ErrResourceNotFound
	}
	tier := strings.TrimSpace(live.EnvironmentTier)
	if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DBArchiveEstimateResponse{}, err
	}

	cred, err := s.credRepo.GetCredentialByID(ctx, req.ExecCredentialID)
	if err != nil {
		return model.DBArchiveEstimateResponse{}, err
	}
	if cred.ResourceID != resourceID {
		return model.DBArchiveEstimateResponse{}, ErrSQLExecPlanMismatch
	}
	if !cred.Enabled {
		return model.DBArchiveEstimateResponse{}, fmt.Errorf("%w: execution credential is disabled", ErrSQLExecPlanRejected)
	}

	// Live CMDB endpoint pin check.
	if strings.TrimSpace(live.ProfileHost) == "" ||
		live.ProfilePort < 1 || live.ProfilePort > 65535 ||
		!strings.EqualFold(strings.TrimSpace(live.ProfileHost), strings.TrimSpace(cred.BoundHost)) ||
		live.ProfilePort != cred.BoundPort {
		return model.DBArchiveEstimateResponse{}, ErrDBDiagTargetDrift
	}

	matchedDB, dbAllowed := findAllowedDatabase(cred.AllowedDatabases, dbName)
	if dbAllowed {
		dbName = matchedDB
	}
	modeAllowed := model.ModeCompatibleWithEngine(cred.Engine, model.SQLExecModeThrottledArchive) &&
		containsFold(cred.AllowedModes, model.SQLExecModeThrottledArchive)

	rawDSN, err := s.keyring.DecryptContext(ctx, DBExecCredentialAAD(cred.SecretRef), cred.DSNCiphertext)
	if err != nil {
		return model.DBArchiveEstimateResponse{}, errors.New("failed to decrypt execution credential")
	}

	policy := sqlexec.DSNPolicy{
		IsProduction:    s.sqlExecCfg.IsProduction,
		SSRF:            s.sqlExecCfg.SSRFPolicy(),
		AllowUnixSocket: s.sqlExecCfg.AllowUnixSocket,
		ConnectTimeout:  5 * time.Second,
	}
	pin := sqlexec.TargetPin{
		Host: strings.TrimSpace(cred.BoundHost),
		Port: cred.BoundPort,
	}

	val, err := s.archiveValidateFn(ctx, sqlexec.ArchiveValidateInput{
		ResourceID:            resourceID,
		Engine:                cred.Engine,
		RawDSN:                rawDSN,
		DatabaseName:          dbName,
		SchemaName:            schemaName,
		TableName:             tableName,
		WherePredicate:        req.WherePredicate,
		ArchiveAction:         action,
		ArchiveTargetTable:    archiveTargetTable,
		MaxDMLRowsPerChange:   cred.MaxDMLRowsPerChange,
		CredentialModeAllowed: modeAllowed,
		DatabaseAllowed:       dbAllowed,
		Policy:                policy,
		Pin:                   pin,
	})
	if err != nil {
		if errors.Is(err, sqlexec.ErrDSNHostPortMismatch) {
			return model.DBArchiveEstimateResponse{}, ErrDBDiagTargetDrift
		}
		if errors.Is(err, sqlexec.ErrTargetUnreachable) {
			return model.DBArchiveEstimateResponse{}, ErrDBDiagUnreachable
		}
		if errors.Is(err, sqlexec.ErrUnsupportedEngine) {
			return model.DBArchiveEstimateResponse{}, ErrDBDiagTargetUnsupported
		}
		return model.DBArchiveEstimateResponse{}, mapSQLExecInspectError(err)
	}
	return val.Estimate, nil
}

// ScanGhostOrphans serves GET /databases/{id}/maintenance/ghost-orphans for
// authenticated operators (admin|editor|viewer) on MySQL targets with live
// AccessScope 404 isolation, fail-closed production MFA, live CMDB endpoint
// drift verification, and 3-layer active migration exclusion + >=24h cooldown.
func (s *DBMaintenanceService) ScanGhostOrphans(
	ctx context.Context,
	actor AuthenticatedUser,
	resourceID uint64,
	cooldownHours int,
) (model.DBGhostOrphanScanResponse, error) {
	if actor.ID == 0 {
		return model.DBGhostOrphanScanResponse{}, ErrQueryCredentialForbidden
	}
	if resourceID == 0 {
		return model.DBGhostOrphanScanResponse{}, fmt.Errorf("%w: database id must be positive", ErrValidationFailed)
	}
	if cooldownHours == 0 {
		cooldownHours = model.DefaultGhostOrphanCooldownHours
	}
	if cooldownHours < model.MinGhostOrphanCooldownHours || cooldownHours > model.MaxGhostOrphanCooldownHours {
		return model.DBGhostOrphanScanResponse{}, fmt.Errorf("%w: cooldownHours must be between %d and %d", ErrValidationFailed, model.MinGhostOrphanCooldownHours, model.MaxGhostOrphanCooldownHours)
	}
	if s == nil || s.repo == nil || s.diagRepo == nil || s.keyring == nil {
		return model.DBGhostOrphanScanResponse{}, errors.New("maintenance service dependencies are not configured")
	}

	state, err := s.diagRepo.GetTargetWithLiveStateByResourceID(ctx, resourceID)
	if err != nil {
		return model.DBGhostOrphanScanResponse{}, err
	}
	if state == nil || state.OutOfScope || !state.Target.Enabled {
		return model.DBGhostOrphanScanResponse{}, ErrDBDiagTargetNotFound
	}
	tier := strings.TrimSpace(state.Live.EnvironmentTier)
	if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DBGhostOrphanScanResponse{}, err
	}

	engine := strings.ToLower(strings.TrimSpace(state.Target.Engine))
	if engine != model.DBDiagEngineMySQL {
		return model.DBGhostOrphanScanResponse{}, fmt.Errorf("%w: gh-ost orphan discovery is only supported for mysql targets", ErrDBDiagTargetUnsupported)
	}

	if state.Live.Archived ||
		state.Live.ResourceType != string(model.ResourceTypeDatabaseInstance) ||
		strings.TrimSpace(state.Live.ProfileHost) == "" ||
		state.Live.ProfilePort < 1 || state.Live.ProfilePort > 65535 ||
		!strings.EqualFold(strings.TrimSpace(state.Live.ProfileHost), strings.TrimSpace(state.Target.BoundHost)) ||
		state.Live.ProfilePort != state.Target.BoundPort {
		return model.DBGhostOrphanScanResponse{}, ErrDBDiagTargetDrift
	}

	clusterKey, memberIDs, err := s.repo.ResolveClusterMaintenanceScope(ctx, resourceID)
	if err != nil {
		return model.DBGhostOrphanScanResponse{}, err
	}
	activeRefs, err := s.repo.ListActiveGhostExecutionsOnCluster(ctx, memberIDs)
	if err != nil {
		return model.DBGhostOrphanScanResponse{}, err
	}
	activeGhostExecs := make([]sqlexec.ActiveGhostExecution, 0, len(activeRefs))
	for _, a := range activeRefs {
		activeGhostExecs = append(activeGhostExecs, sqlexec.ActiveGhostExecution{
			ExecutionKey: a.ExecutionKey,
			DatabaseName: a.DatabaseName,
			TableName:    a.TableName,
		})
	}

	cred := state.DiagCred
	if cred.DSNCiphertext == "" {
		loaded, cErr := s.diagRepo.GetCredentialByID(ctx, state.Target.DiagCredentialID)
		if cErr != nil {
			return model.DBGhostOrphanScanResponse{}, cErr
		}
		cred = *loaded
	}
	rawDSN, err := s.keyring.DecryptContext(ctx, DBDiagCredentialAAD(cred.CredentialKind, cred.SecretRef), cred.DSNCiphertext)
	if err != nil {
		return model.DBGhostOrphanScanResponse{}, errors.New("failed to decrypt diagnostic credential")
	}

	isProdTarget := tier == "" || strings.EqualFold(tier, model.EnvironmentTierProduction) || s.diagCfg.IsProduction
	policy := sqlexec.DSNPolicy{
		IsProduction:    isProdTarget,
		SSRF:            s.diagCfg.SSRFPolicy(),
		AllowUnixSocket: s.sqlExecCfg.AllowUnixSocket,
		ConnectTimeout:  5 * time.Second,
	}
	pin := sqlexec.TargetPin{
		Host: strings.TrimSpace(state.Live.ProfileHost),
		Port: state.Live.ProfilePort,
	}

	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	items, scanErr := s.ghostScanFn(ctx, rawDSN, policy, pin, sqlexec.GhostOrphanScanOptions{
		MinCooldownHours:      cooldownHours,
		Now:                   now,
		ActiveGhostExecutions: activeGhostExecs,
	})
	if scanErr != nil {
		if errors.Is(scanErr, sqlexec.ErrDSNHostPortMismatch) {
			return model.DBGhostOrphanScanResponse{}, ErrDBDiagTargetDrift
		}
		if errors.Is(scanErr, sqlexec.ErrUnsupportedEngine) {
			return model.DBGhostOrphanScanResponse{}, ErrDBDiagTargetUnsupported
		}
		if errors.Is(scanErr, sqlexec.ErrDSNInvalid) ||
			errors.Is(scanErr, sqlexec.ErrDSNTargetBlocked) ||
			errors.Is(scanErr, sqlexec.ErrDSNTLSRequired) {
			return model.DBGhostOrphanScanResponse{}, mapSQLExecDSNError(scanErr)
		}
		return model.DBGhostOrphanScanResponse{}, ErrDBDiagUnreachable
	}
	if items == nil {
		items = []model.DBGhostOrphanItem{}
	}

	eligibleCount := 0
	var totalReclaimable uint64
	for _, it := range items {
		totalReclaimable += it.SizeBytes
		if it.EligibleForCleanup {
			eligibleCount++
		}
	}

	return model.DBGhostOrphanScanResponse{
		ResourceID:            resourceID,
		Engine:                model.DBDiagEngineMySQL,
		ClusterLockKey:        clusterKey,
		MinCooldownHours:      cooldownHours,
		ScannedAt:             now,
		TotalOrphans:          len(items),
		EligibleCount:         eligibleCount,
		TotalReclaimableBytes: totalReclaimable,
		Items:                 items,
	}, nil
}
