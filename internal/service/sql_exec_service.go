package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqlexec"
)

// SQLExecStepUpVerifier verifies single-use RFC 6238 step-up TOTP codes for
// production SQL change execution admission, rollback, and reconciliation.
type SQLExecStepUpVerifier interface {
	VerifyStepUpTOTP(ctx context.Context, userID uint64, code string) (string, error)
	IsUserMFAEnabled(ctx context.Context, userID uint64) (bool, error)
}

type pgLocalRollbackExecFunc func(
	ctx context.Context,
	rawDSN string,
	policy sqlexec.DSNPolicy,
	pin sqlexec.TargetPin,
	step model.SQLExecPlanStep,
	coords model.SQLExecRecoveryCoords,
	bounds model.SQLExecPlanBounds,
) sqlexec.PGRollbackResult

// SQLExecService orchestrates governed managed SQL execution admission, status
// inspection, operator control signals, PostgreSQL CAS local rollback, and
// audited admin reconciliation of ambiguous ('unknown') runs.
type SQLExecService struct {
	repo       SQLExecRepository
	stepUp     SQLExecStepUpVerifier
	clock      Clock
	keyring    *credvault.Keyring
	cfg        config.SQLExecConfig
	rollbackFn pgLocalRollbackExecFunc
	metrics    SQLExecMetricsObserver
}

// NewSQLExecService constructs a SQLExecService.
func NewSQLExecService(repo SQLExecRepository, stepUp SQLExecStepUpVerifier, clock Clock) *SQLExecService {
	if clock == nil {
		clock = realSystemClock{}
	}
	exec := sqlexec.NewExecutor()
	return &SQLExecService{
		repo:       repo,
		stepUp:     stepUp,
		clock:      clock,
		rollbackFn: exec.ExecutePGLocalRollback,
	}
}

// WithRollbackSupport wires Vault decryption and DSN policy required to execute
// governed PostgreSQL target-local CAS rollback.
func (s *SQLExecService) WithRollbackSupport(keyring *credvault.Keyring, cfg config.SQLExecConfig) *SQLExecService {
	if s != nil {
		s.keyring = keyring
		s.cfg = cfg
	}
	return s
}

// WithPGRollbackExecutor overrides PostgreSQL local rollback execution for tests.
func (s *SQLExecService) WithPGRollbackExecutor(fn pgLocalRollbackExecFunc) *SQLExecService {
	if s != nil && fn != nil {
		s.rollbackFn = fn
	}
	return s
}

// WithMetricsObserver wires zero-DB-scrape SQL execution metrics observation.
func (s *SQLExecService) WithMetricsObserver(obs SQLExecMetricsObserver) *SQLExecService {
	if s != nil {
		s.metrics = obs
	}
	return s
}

func (s *SQLExecService) recordRollback(engine, outcome string) {
	if s != nil && s.metrics != nil {
		s.metrics.RecordSQLExecRollback(engine, outcome)
	}
}

// GetExecution returns the 1:1 managed execution record and its steps for
// changeID under live AccessScope and production MFA tier enforcement.
func (s *SQLExecService) GetExecution(ctx context.Context, changeID uint64) (model.ChangeSQLExecution, error) {
	if changeID == 0 {
		return model.ChangeSQLExecution{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	execItem, parentTier, targetTier, err := s.repo.GetExecutionByChangeID(ctx, changeID)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if err := RequireMFAForProductionTier(ctx, parentTier); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if err := RequireMFAForProductionTier(ctx, &targetTier); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if execItem.Steps == nil {
		execItem.Steps = []model.ChangeSQLExecutionStep{}
	}
	return execItem, nil
}

// AdmitExecution verifies live plan pinning, production Step-Up TOTP, and
// atomically transitions change_requests approved -> executing while queueing
// one execution row and acquiring the target database mutual-exclusion lock.
func (s *SQLExecService) AdmitExecution(
	ctx context.Context,
	actor AuthenticatedUser,
	changeID uint64,
	req model.ChangeSQLExecutionAdmitRequest,
) (model.ChangeSQLExecution, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ChangeSQLExecution{}, ErrQueryCredentialForbidden
	}
	if changeID == 0 {
		return model.ChangeSQLExecution{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	normPlanSHA := strings.ToLower(strings.TrimSpace(req.ExpectedPlanSHA256))
	if !model.IsValidLowerHex64(normPlanSHA) {
		return model.ChangeSQLExecution{}, fmt.Errorf("%w: expectedPlanSha256 must be a 64-character lowercase hex SHA-256 digest", ErrValidationFailed)
	}
	req.ExpectedPlanSHA256 = normPlanSHA

	if req.FreezeOverride {
		reason, err := model.ValidateGovernanceText("freezeOverrideReason", req.FreezeOverrideReason, model.MinFreezeOverrideReasonRunes, model.MaxFreezeOverrideReasonRunes, false)
		if err != nil {
			return model.ChangeSQLExecution{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.FreezeOverrideReason = reason
		if actor.Role != "admin" {
			return model.ChangeSQLExecution{}, ErrChangeFreezeOverrideDenied
		}
	}

	// Non-locking scoped preflight BEFORE consuming single-use Step-Up TOTP so
	// stale/invalid/out-of-scope requests never burn a 30s TOTP step.
	preflight, err := s.repo.GetAdmitPreflight(ctx, changeID)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if err := RequireMFAForProductionTier(ctx, preflight.ParentEnvironmentTier); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	effectiveTargetTier := preflight.TargetEnvironmentTier
	if preflight.RolloutStageTouchesProduction {
		effectiveTargetTier = model.EnvironmentTierProduction
	}
	if effectiveTargetTier != "" {
		tTier := effectiveTargetTier
		if err := RequireMFAForProductionTier(ctx, &tTier); err != nil {
			return model.ChangeSQLExecution{}, err
		}
	}
	if preflight.ExecutionKind != model.ChangeExecutionKindManagedSQL {
		return model.ChangeSQLExecution{}, ErrSQLExecInvalidState
	}
	if preflight.ExecutionStatus != "" {
		return model.ChangeSQLExecution{}, ErrSQLExecInvalidState
	}
	if preflight.ChangeStatus != model.ChangeStatusApproved {
		return model.ChangeSQLExecution{}, ErrChangeInvalidTransition
	}
	if preflight.ApprovedPlanID == nil || preflight.ApprovedPlanSHA256 != req.ExpectedPlanSHA256 {
		return model.ChangeSQLExecution{}, ErrSQLExecPlanMismatch
	}

	stepUpProof, err := s.verifyStepUpIfRequired(ctx, actor.ID, preflight.ParentEnvironmentTier, effectiveTargetTier, req.TOTPCode)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}

	execItem, err := s.repo.AdmitExecutionWithAudit(ctx, actor, changeID, req, stepUpProof)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if s.metrics != nil {
		tier := preflight.TargetEnvironmentTier
		if tier == "" && preflight.ParentEnvironmentTier != nil {
			tier = *preflight.ParentEnvironmentTier
		}
		s.metrics.RecordSQLExecAdmitted(execItem.Engine, execItem.ExecutionMode, tier)
	}
	return execItem, nil
}

// ScheduleExecution arms an approved managed_sql change request for automated
// maintenance window execution after verifying plan pin, future window bounds,
// live MFA, and single-use Step-Up TOTP on production/unknown tiers.
func (s *SQLExecService) ScheduleExecution(
	ctx context.Context,
	actor AuthenticatedUser,
	changeID uint64,
	req model.ChangeSQLExecutionScheduleRequest,
) (model.ChangeRequest, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ChangeRequest{}, ErrQueryCredentialForbidden
	}
	if changeID == 0 {
		return model.ChangeRequest{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	if req.ScheduledExecuteAt.IsZero() {
		return model.ChangeRequest{}, fmt.Errorf("%w: scheduledExecuteAt is required", ErrValidationFailed)
	}
	if req.ScheduledWindowID != nil && *req.ScheduledWindowID == 0 {
		return model.ChangeRequest{}, fmt.Errorf("%w: scheduledWindowId must be positive", ErrValidationFailed)
	}
	normPlanSHA := strings.ToLower(strings.TrimSpace(req.ExpectedPlanSHA256))
	if !model.IsValidLowerHex64(normPlanSHA) {
		return model.ChangeRequest{}, fmt.Errorf("%w: expectedPlanSha256 must be a 64-character lowercase hex SHA-256 digest", ErrValidationFailed)
	}
	req.ExpectedPlanSHA256 = normPlanSHA

	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	schedAt := req.ScheduledExecuteAt.UTC().Truncate(time.Microsecond)
	if !schedAt.After(now) {
		return model.ChangeRequest{}, fmt.Errorf("%w: scheduledExecuteAt must be in the future", ErrValidationFailed)
	}
	if schedAt.After(now.Add(model.MaxChangeScheduleLeadTime)) {
		return model.ChangeRequest{}, fmt.Errorf("%w: scheduledExecuteAt must be within 30 days", ErrValidationFailed)
	}
	req.ScheduledExecuteAt = schedAt

	schedRepo, ok := s.repo.(SQLExecScheduleRepository)
	if !ok {
		return model.ChangeRequest{}, errors.New("scheduled execution repository is not configured")
	}

	// Non-locking scoped preflight BEFORE consuming single-use Step-Up TOTP.
	preflight, err := schedRepo.GetSchedulePreflight(ctx, changeID)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	if err := RequireMFAForProductionTier(ctx, preflight.ParentEnvironmentTier); err != nil {
		return model.ChangeRequest{}, err
	}
	if preflight.TargetEnvironmentTier != "" {
		tTier := preflight.TargetEnvironmentTier
		if err := RequireMFAForProductionTier(ctx, &tTier); err != nil {
			return model.ChangeRequest{}, err
		}
	}
	if preflight.ExecutionKind != model.ChangeExecutionKindManagedSQL || preflight.ExecutionStatus != "" || preflight.BelongsToRollout {
		return model.ChangeRequest{}, ErrSQLExecInvalidState
	}
	if preflight.ChangeStatus != model.ChangeStatusApproved {
		return model.ChangeRequest{}, ErrChangeInvalidTransition
	}
	if preflight.ApprovalExpiresAt == nil || !schedAt.Before(preflight.ApprovalExpiresAt.UTC()) {
		return model.ChangeRequest{}, ErrChangeApprovalExpired
	}
	if preflight.ApprovedPlanID == nil || preflight.ApprovedPlanSHA256 != req.ExpectedPlanSHA256 {
		return model.ChangeRequest{}, ErrSQLExecPlanMismatch
	}

	stepUpProof, err := s.verifyStepUpIfRequired(ctx, actor.ID, preflight.ParentEnvironmentTier, preflight.TargetEnvironmentTier, req.TOTPCode)
	if err != nil {
		return model.ChangeRequest{}, err
	}
	return schedRepo.ScheduleExecutionWithAudit(ctx, actor, changeID, req, stepUpProof, now)
}

// CancelScheduledExecution cancels an armed or held scheduled execution and
// clears its sealed Step-Up proof reference.
func (s *SQLExecService) CancelScheduledExecution(
	ctx context.Context,
	actor AuthenticatedUser,
	changeID uint64,
	req model.ChangeSQLExecutionScheduleCancelRequest,
) (model.ChangeRequest, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ChangeRequest{}, ErrQueryCredentialForbidden
	}
	if changeID == 0 {
		return model.ChangeRequest{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	reason, err := model.ValidateGovernanceText("reason", req.Reason, 0, model.MaxChangeRejectionRunes, false)
	if err != nil {
		return model.ChangeRequest{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	schedRepo, ok := s.repo.(SQLExecScheduleRepository)
	if !ok {
		return model.ChangeRequest{}, errors.New("scheduled execution repository is not configured")
	}
	return schedRepo.CancelScheduledExecutionWithAudit(ctx, actor, changeID, reason, s.clock.Now().UTC().Truncate(time.Microsecond))
}

// ReconcileExecution allows a fresh administrator (with Step-Up TOTP on
// production) to settle an ambiguous ('unknown') SQL execution and its parent
// change request atomically, releasing uk_cse_active_target_db and recording
// immutable audit evidence.
func (s *SQLExecService) ReconcileExecution(
	ctx context.Context,
	actor AuthenticatedUser,
	changeID uint64,
	req model.ChangeSQLExecutionReconcileRequest,
) (model.ChangeSQLExecution, error) {
	if actor.ID == 0 || actor.Role != "admin" {
		return model.ChangeSQLExecution{}, ErrQueryCredentialForbidden
	}
	if changeID == 0 {
		return model.ChangeSQLExecution{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	finalOutcome, err := model.ValidateSQLExecReconcileOutcome(req.FinalOutcome)
	if err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	note, err := model.ValidateGovernanceText("note", req.Note, model.MinSQLExecReconcileNoteRunes, model.MaxSQLExecReconcileNoteRunes, true)
	if err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	preflight, err := s.repo.GetAdmitPreflight(ctx, changeID)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if err := RequireMFAForProductionTier(ctx, preflight.ParentEnvironmentTier); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if preflight.TargetEnvironmentTier != "" {
		tTier := preflight.TargetEnvironmentTier
		if err := RequireMFAForProductionTier(ctx, &tTier); err != nil {
			return model.ChangeSQLExecution{}, err
		}
	}
	if preflight.ExecutionStatus == "" {
		return model.ChangeSQLExecution{}, ErrSQLExecNotFound
	}
	if preflight.ExecutionStatus != model.SQLExecStatusUnknown {
		return model.ChangeSQLExecution{}, ErrSQLExecInvalidState
	}

	stepUpProof, err := s.verifyStepUpIfRequired(ctx, actor.ID, preflight.ParentEnvironmentTier, preflight.TargetEnvironmentTier, req.TOTPCode)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}

	updated, err := s.repo.ReconcileUnknownExecutionWithAudit(ctx, actor, changeID, finalOutcome, note, stepUpProof)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if s.metrics != nil {
		s.metrics.RecordSQLExecReconcile(finalOutcome)
	}
	return updated, nil
}

// ControlExecution issues pause, resume, cancel, or throttle_update control
// signals on an active or paused managed SQL execution under live AccessScope
// and production MFA enforcement. Resume re-verifies freezes, credential
// policy_version, and CMDB endpoint drift before re-queueing.
func (s *SQLExecService) ControlExecution(
	ctx context.Context,
	actor AuthenticatedUser,
	changeID uint64,
	req model.ChangeSQLExecutionControlRequest,
) (model.ChangeSQLExecution, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ChangeSQLExecution{}, ErrQueryCredentialForbidden
	}
	if changeID == 0 {
		return model.ChangeSQLExecution{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	action, err := model.ValidateSQLExecControlAction(req.Action)
	if err != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	req.Action = action

	if action == model.SQLExecSignalThrottleUpdate {
		if req.BatchSize == nil && req.SleepMs == nil && req.MaxLagMs == nil {
			return model.ChangeSQLExecution{}, fmt.Errorf("%w: throttle_update requires at least one of batchSize, sleepMs, or maxLagMs", ErrValidationFailed)
		}
		if req.BatchSize != nil && (*req.BatchSize < model.MinArchiveMinBatchSize || *req.BatchSize > model.MaxArchiveMaxBatchSize) {
			return model.ChangeSQLExecution{}, fmt.Errorf("%w: batchSize must be between %d and %d", ErrValidationFailed, model.MinArchiveMinBatchSize, model.MaxArchiveMaxBatchSize)
		}
		if req.SleepMs != nil && *req.SleepMs > model.MaxSQLExecSleepMs {
			return model.ChangeSQLExecution{}, fmt.Errorf("%w: sleepMs must be between 0 and %d", ErrValidationFailed, model.MaxSQLExecSleepMs)
		}
		if req.MaxLagMs != nil && *req.MaxLagMs > model.MaxSQLExecMaxLagMs {
			return model.ChangeSQLExecution{}, fmt.Errorf("%w: maxLagMs must be between 0 and %d", ErrValidationFailed, model.MaxSQLExecMaxLagMs)
		}
	} else if req.BatchSize != nil || req.SleepMs != nil || req.MaxLagMs != nil {
		return model.ChangeSQLExecution{}, fmt.Errorf("%w: batchSize, sleepMs, and maxLagMs are only permitted for action=throttle_update", ErrValidationFailed)
	}

	updated, err := s.repo.ControlExecutionWithAudit(ctx, actor, changeID, req)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if s.metrics != nil && req.Action == model.SQLExecSignalCancel && updated.Status == model.SQLExecStatusCancelled {
		s.metrics.RecordSQLExecCompleted(updated.Engine, updated.ExecutionMode, model.SQLExecStatusCancelled, -1)
	}
	return updated, nil
}

// ApproveCutover authorizes a waiting mysql_ghost execution (status=awaiting_cutover)
// to proceed to final atomic table swap under live AccessScope, live CMDB/credential
// checks, per-window freeze checks, and single-use Step-Up TOTP on production.
func (s *SQLExecService) ApproveCutover(
	ctx context.Context,
	actor AuthenticatedUser,
	changeID uint64,
	req model.ChangeSQLExecutionCutoverRequest,
) (res model.ChangeSQLExecution, err error) {
	defer func() {
		if s.metrics == nil {
			return
		}
		if err != nil {
			s.metrics.RecordSQLExecCutover("rejected")
		} else {
			s.metrics.RecordSQLExecCutover("approved")
		}
	}()
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ChangeSQLExecution{}, ErrQueryCredentialForbidden
	}
	if changeID == 0 {
		return model.ChangeSQLExecution{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}

	rbCtx, err := s.repo.GetRollbackContext(ctx, changeID)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if err := RequireMFAForProductionTier(ctx, rbCtx.ParentEnvironmentTier); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if rbCtx.TargetEnvironmentTier != "" {
		tTier := rbCtx.TargetEnvironmentTier
		if err := RequireMFAForProductionTier(ctx, &tTier); err != nil {
			return model.ChangeSQLExecution{}, err
		}
	}
	if rbCtx.LiveResource.EnvironmentTier != "" {
		liveTier := rbCtx.LiveResource.EnvironmentTier
		if err := RequireMFAForProductionTier(ctx, &liveTier); err != nil {
			return model.ChangeSQLExecution{}, err
		}
	}
	if rbCtx.Execution.Status != model.SQLExecStatusAwaitingCutover ||
		rbCtx.Execution.ExecutionMode != model.SQLExecModeMySQLGhost {
		return model.ChangeSQLExecution{}, ErrSQLExecInvalidState
	}
	if err := validateLiveRollbackTargetAndCred(rbCtx); err != nil {
		return model.ChangeSQLExecution{}, err
	}
	for _, bw := range rbCtx.BlockingFreezes {
		if !rbCtx.Change.FreezeOverride ||
			rbCtx.Change.FreezeOverrideWindowID == nil ||
			bw.ID != *rbCtx.Change.FreezeOverrideWindowID ||
			!bw.AllowEmergencyOverride {
			return model.ChangeSQLExecution{}, ErrChangeFreezeActive
		}
	}

	stepUpProof, err := s.verifyStepUpIfRequired(ctx, actor.ID, rbCtx.ParentEnvironmentTier, rbCtx.TargetEnvironmentTier, req.TOTPCode)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	return s.repo.ApproveCutoverWithAudit(ctx, actor, changeID, stepUpProof)
}

// RequestFlashbackPlan enqueues a read-only sanitized binlogviz flashback --plan
// (--conflict guard) preview on an eligible active pull-mode DDL runner for a
// completed MySQL/Percona/MariaDB DML execution (dml_single_tx or dml_batched).
func (s *SQLExecService) RequestFlashbackPlan(
	ctx context.Context,
	actor AuthenticatedUser,
	changeID uint64,
) (model.ChangeSQLExecutionFlashbackPlanResponse, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, ErrQueryCredentialForbidden
	}
	if changeID == 0 {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	rbCtx, err := s.repo.GetRollbackContext(ctx, changeID)
	if err != nil {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, err
	}
	if err := RequireMFAForProductionTier(ctx, rbCtx.ParentEnvironmentTier); err != nil {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, err
	}
	if rbCtx.TargetEnvironmentTier != "" {
		tTier := rbCtx.TargetEnvironmentTier
		if err := RequireMFAForProductionTier(ctx, &tTier); err != nil {
			return model.ChangeSQLExecutionFlashbackPlanResponse{}, err
		}
	}
	if rbCtx.LiveResource.EnvironmentTier != "" {
		liveTier := rbCtx.LiveResource.EnvironmentTier
		if err := RequireMFAForProductionTier(ctx, &liveTier); err != nil {
			return model.ChangeSQLExecutionFlashbackPlanResponse{}, err
		}
	}
	switch rbCtx.Execution.Status {
	case model.SQLExecStatusSucceeded, model.SQLExecStatusCancelled, model.SQLExecStatusFailed:
	default:
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, ErrSQLExecInvalidState
	}
	if rbCtx.Execution.Engine != model.DBExecEngineMySQL ||
		(rbCtx.Execution.ExecutionMode != model.SQLExecModeDMLSingleTX && rbCtx.Execution.ExecutionMode != model.SQLExecModeDMLBatched) ||
		rbCtx.Execution.RecoveryCoords == nil ||
		(strings.TrimSpace(rbCtx.Execution.RecoveryCoords.MySQLGTID) == "" && strings.TrimSpace(rbCtx.Execution.RecoveryCoords.PreBinlogFile) == "") {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, ErrSQLExecRollbackUnavailable
	}
	if err := validateLiveRollbackTargetAndCred(rbCtx); err != nil {
		return model.ChangeSQLExecutionFlashbackPlanResponse{}, err
	}
	return s.repo.EnqueueFlashbackPlanWithAudit(ctx, actor, changeID)
}

// RollbackExecution executes governed drift-safe rollback:
//   - PostgreSQL dml_batched: synchronous CAS target-local rollback via _controlhub_rollback.rb_<key>.
//   - MySQL/Percona/MariaDB dml_single_tx / dml_batched: requires pinned expectedFlashbackPlanSha256
//     from /flashback-plan, Step-Up TOTP, live freeze check, and dispatches lock-holding
//     binlogviz flashback --conflict guard + verify apply to an authorized pull-mode DDL runner.
func (s *SQLExecService) RollbackExecution(
	ctx context.Context,
	actor AuthenticatedUser,
	changeID uint64,
	req model.ChangeSQLExecutionRollbackRequest,
) (model.ChangeSQLExecutionRollbackResponse, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ChangeSQLExecutionRollbackResponse{}, ErrQueryCredentialForbidden
	}
	if changeID == 0 {
		return model.ChangeSQLExecutionRollbackResponse{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	reason, err := model.ValidateGovernanceText("reason", req.Reason, model.MinSQLExecRollbackReasonRune, model.MaxSQLExecRollbackReasonRune, true)
	if err != nil {
		return model.ChangeSQLExecutionRollbackResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if s.keyring == nil {
		return model.ChangeSQLExecutionRollbackResponse{}, errors.New("credential vault keyring is not configured for rollback")
	}

	rbCtx, err := s.repo.GetRollbackContext(ctx, changeID)
	if err != nil {
		return model.ChangeSQLExecutionRollbackResponse{}, err
	}
	eng := rbCtx.Execution.Engine
	if err := RequireMFAForProductionTier(ctx, rbCtx.ParentEnvironmentTier); err != nil {
		s.recordRollback(eng, "rejected")
		return model.ChangeSQLExecutionRollbackResponse{}, err
	}
	if rbCtx.TargetEnvironmentTier != "" {
		tTier := rbCtx.TargetEnvironmentTier
		if err := RequireMFAForProductionTier(ctx, &tTier); err != nil {
			s.recordRollback(eng, "rejected")
			return model.ChangeSQLExecutionRollbackResponse{}, err
		}
	}

	switch rbCtx.Execution.Status {
	case model.SQLExecStatusSucceeded, model.SQLExecStatusCancelled, model.SQLExecStatusFailed:
	default:
		s.recordRollback(eng, "rejected")
		return model.ChangeSQLExecutionRollbackResponse{}, ErrSQLExecInvalidState
	}

	if rbCtx.LiveResource.EnvironmentTier != "" {
		liveTier := rbCtx.LiveResource.EnvironmentTier
		if err := RequireMFAForProductionTier(ctx, &liveTier); err != nil {
			s.recordRollback(eng, "rejected")
			return model.ChangeSQLExecutionRollbackResponse{}, err
		}
	}
	if err := validateLiveRollbackTargetAndCred(rbCtx); err != nil {
		s.recordRollback(eng, "rejected")
		return model.ChangeSQLExecutionRollbackResponse{}, err
	}
	if len(rbCtx.BlockingFreezes) > 0 {
		s.recordRollback(eng, "rejected")
		return model.ChangeSQLExecutionRollbackResponse{}, ErrChangeFreezeActive
	}

	if rbCtx.Execution.Engine == model.DBExecEngineMySQL {
		return s.rollbackMySQLFlashback(ctx, actor, changeID, reason, req, rbCtx)
	}

	if rbCtx.Execution.Engine != model.DBExecEnginePostgreSQL ||
		rbCtx.Execution.ExecutionMode != model.SQLExecModeDMLBatched ||
		rbCtx.Execution.RecoveryCoords == nil ||
		rbCtx.Execution.RecoveryCoords.PGRollbackSchema != model.PGRollbackSchemaName ||
		!model.IsValidPGRollbackTableName(rbCtx.Execution.RecoveryCoords.PGRollbackTable) ||
		len(rbCtx.Plan.RenderedSteps) == 0 {
		s.recordRollback(eng, "rejected")
		return model.ChangeSQLExecutionRollbackResponse{}, ErrSQLExecRollbackUnavailable
	}

	stepUpProof, err := s.verifyStepUpIfRequired(ctx, actor.ID, rbCtx.ParentEnvironmentTier, rbCtx.TargetEnvironmentTier, req.TOTPCode)
	if err != nil {
		s.recordRollback(eng, "rejected")
		return model.ChangeSQLExecutionRollbackResponse{}, err
	}

	// Atomically acquire the lock-holding rollback lease (status='running',
	// uk_cse_active_target_db held) strictly BEFORE opening PostgreSQL!
	rollbackLeaseTTL := defaultSQLExecLeaseTTL
	lock, err := s.repo.BeginRollbackWithAudit(ctx, actor, changeID, reason, stepUpProof, rollbackLeaseTTL)
	if err != nil {
		s.recordRollback(eng, "rejected")
		return model.ChangeSQLExecutionRollbackResponse{}, err
	}
	lockAcquiredAt := s.clock.Now()

	// Always settle using a bounded detached context.Background() (15s) fenced on
	// (id, lease_token, attempt_epoch) so an HTTP client disconnect after PG commit
	// never loses settlement!
	settleRollback := func(outcome string, tel model.SQLExecRollbackTelemetry, errCode, errSummary string) (model.ChangeSQLExecution, error) {
		settleCtx, settleCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer settleCancel()
		return s.repo.FinalizeRollbackWithAudit(settleCtx, actor, SQLExecRollbackFinalizeInput{
			ExecutionID:     lock.ExecutionID,
			ChangeRequestID: lock.ChangeRequestID,
			LeaseToken:      lock.LeaseToken,
			AttemptEpoch:    lock.AttemptEpoch,
			StepOrdinal:     lock.StepOrdinal,
			PreviousStatus:  lock.PreviousStatus,
			Outcome:         outcome,
			Telemetry:       tel,
			ErrorCode:       errCode,
			ErrorSummary:    errSummary,
			Reason:          reason,
			StepUpProofRef:  stepUpProof,
			Now:             s.clock.Now().UTC().Truncate(time.Microsecond),
		})
	}

	rawDSN, err := s.keyring.DecryptContext(ctx, DBExecCredentialAAD(lock.Credential.SecretRef), lock.Credential.DSNCiphertext)
	if err != nil {
		_, _ = settleRollback(model.SQLExecStatusFailed, model.SQLExecRollbackTelemetry{RollbackTable: lock.RecoveryCoords.PGRollbackTable}, model.SQLExecErrTargetError, "failed to decrypt execution credential")
		s.recordRollback(model.DBExecEnginePostgreSQL, "failed")
		return model.ChangeSQLExecutionRollbackResponse{}, errors.New("failed to decrypt execution credential")
	}

	policy := sqlexec.DSNPolicy{
		IsProduction:    s.cfg.IsProduction,
		SSRF:            s.cfg.SSRFPolicy(),
		AllowUnixSocket: s.cfg.AllowUnixSocket,
		ConnectTimeout:  5 * time.Second,
	}
	pin := sqlexec.TargetPin{
		Host: strings.TrimSpace(lock.Credential.BoundHost),
		Port: lock.Credential.BoundPort,
	}

	// Renew rollback lease while PostgreSQL CAS rollback runs so long rollbacks
	// stay leased and lost leases cancel cleanly before opening the next batch.
	rbRunCtx, cancelRB := context.WithCancel(ctx)
	renewDone := make(chan struct{})
	go s.renewRollbackLeaseLoop(rbRunCtx, lock, lockAcquiredAt.Add(rollbackLeaseTTL), rollbackLeaseTTL, cancelRB, renewDone)

	res := s.rollbackFn(rbRunCtx, rawDSN, policy, pin, lock.Plan.RenderedSteps[0], lock.RecoveryCoords, lock.Plan.Bounds)
	cancelRB()
	<-renewDone

	updatedExec, settleErr := settleRollback(string(res.Outcome), res.Telemetry, res.ErrorCode, res.ErrorSummary)
	if settleErr != nil {
		s.recordRollback(model.DBExecEnginePostgreSQL, "failed")
		return model.ChangeSQLExecutionRollbackResponse{}, settleErr
	}

	switch res.Outcome {
	case sqlexec.ExecOutcomeSucceeded:
		s.recordRollback(model.DBExecEnginePostgreSQL, "succeeded")
		return model.ChangeSQLExecutionRollbackResponse{
			Execution: updatedExec,
			Rollback:  res.Telemetry,
		}, nil
	case sqlexec.ExecOutcomeUnknown:
		s.recordRollback(model.DBExecEnginePostgreSQL, "unknown")
		return model.ChangeSQLExecutionRollbackResponse{
			Execution: updatedExec,
			Rollback:  res.Telemetry,
		}, fmt.Errorf("%w: %s", ErrSQLExecCommitAmbiguous, res.ErrorSummary)
	default:
		s.recordRollback(model.DBExecEnginePostgreSQL, "failed")
		if res.ErrorCode == model.SQLExecErrRollbackUnavailable {
			return model.ChangeSQLExecutionRollbackResponse{}, fmt.Errorf("%w: %s", ErrSQLExecRollbackUnavailable, res.ErrorSummary)
		}
		if res.ErrorCode == model.SQLExecErrPlanMismatch {
			return model.ChangeSQLExecutionRollbackResponse{}, fmt.Errorf("%w: %s", ErrSQLExecPlanMismatch, res.ErrorSummary)
		}
		return model.ChangeSQLExecutionRollbackResponse{}, fmt.Errorf("%w: %s", ErrDBExecCredentialUnreachable, res.ErrorSummary)
	}
}

func (s *SQLExecService) renewRollbackLeaseLoop(
	ctx context.Context,
	lock *SQLExecRollbackLock,
	confirmedExpiresAt time.Time,
	leaseTTL time.Duration,
	cancelRun context.CancelFunc,
	done chan struct{},
) {
	defer close(done)
	safetyMargin := defaultSQLExecLeaseSafetyMargin
	if safetyMargin >= leaseTTL/2 {
		safetyMargin = leaseTTL / 4
	}
	interval := leaseTTL / 3
	if interval < 50*time.Millisecond {
		interval = 50 * time.Millisecond
	}
	safetyDeadline := confirmedExpiresAt.Add(-safetyMargin)
	rem := safetyDeadline.Sub(s.clock.Now())
	if rem <= 0 {
		cancelRun()
		return
	}
	safetyTimer := time.NewTimer(rem)
	defer safetyTimer.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-safetyTimer.C:
			cancelRun()
			return
		case <-ticker.C:
			attemptStart := s.clock.Now()
			renewCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			ok, err := s.repo.RenewExecutionLease(renewCtx, lock.ExecutionID, lock.LeaseToken, lock.AttemptEpoch, leaseTTL)
			cancel()
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				if !s.clock.Now().Before(safetyDeadline) {
					cancelRun()
					return
				}
				continue
			}
			if !ok {
				cancelRun()
				return
			}
			confirmedExpiresAt = attemptStart.Add(leaseTTL)
			safetyDeadline = confirmedExpiresAt.Add(-safetyMargin)
			nextRem := safetyDeadline.Sub(s.clock.Now())
			if nextRem <= 0 {
				cancelRun()
				return
			}
			if !safetyTimer.Stop() {
				select {
				case <-safetyTimer.C:
				default:
				}
			}
			safetyTimer.Reset(nextRem)
		}
	}
}

func (s *SQLExecService) rollbackMySQLFlashback(
	ctx context.Context,
	actor AuthenticatedUser,
	changeID uint64,
	reason string,
	req model.ChangeSQLExecutionRollbackRequest,
	rbCtx *SQLExecRollbackContext,
) (resp model.ChangeSQLExecutionRollbackResponse, err error) {
	defer func() {
		if err != nil {
			s.recordRollback(model.DBExecEngineMySQL, "rejected")
		}
	}()
	if rbCtx.Execution.ExecutionMode != model.SQLExecModeDMLSingleTX &&
		rbCtx.Execution.ExecutionMode != model.SQLExecModeDMLBatched {
		return model.ChangeSQLExecutionRollbackResponse{}, ErrSQLExecRollbackUnavailable
	}
	expectedSHA := strings.ToLower(strings.TrimSpace(req.ExpectedFlashbackPlanSHA256))
	if !model.IsValidLowerHex64(expectedSHA) {
		return model.ChangeSQLExecutionRollbackResponse{}, fmt.Errorf("%w: expectedFlashbackPlanSha256 must be a 64-character lowercase hex SHA-256 digest for MySQL flashback rollback", ErrValidationFailed)
	}
	if rbCtx.Execution.RecoveryCoords == nil ||
		rbCtx.Execution.RecoveryCoords.FlashbackPlan == nil ||
		strings.TrimSpace(rbCtx.Execution.RecoveryCoords.FlashbackPlanSHA256) == "" ||
		rbCtx.Execution.RecoveryCoords.FlashbackPlan.WouldRefuse {
		return model.ChangeSQLExecutionRollbackResponse{}, ErrSQLExecRollbackUnavailable
	}
	if !strings.EqualFold(rbCtx.Execution.RecoveryCoords.FlashbackPlanSHA256, expectedSHA) {
		return model.ChangeSQLExecutionRollbackResponse{}, ErrSQLExecPlanMismatch
	}
	hasRunner, err := s.repo.HasActiveRunnerForTarget(ctx, rbCtx.LiveResource.ResourceID, rbCtx.LiveResource.EnvironmentID, model.DDLRunnerModeBinlogVizFlashback)
	if err != nil {
		return model.ChangeSQLExecutionRollbackResponse{}, err
	}
	if !hasRunner {
		return model.ChangeSQLExecutionRollbackResponse{}, ErrSQLExecRollbackUnavailable
	}

	stepUpProof, err := s.verifyStepUpIfRequired(ctx, actor.ID, rbCtx.ParentEnvironmentTier, rbCtx.TargetEnvironmentTier, req.TOTPCode)
	if err != nil {
		return model.ChangeSQLExecutionRollbackResponse{}, err
	}
	execItem, err := s.repo.BeginMySQLFlashbackRollbackWithAudit(ctx, actor, changeID, expectedSHA, reason, stepUpProof)
	if err != nil {
		return model.ChangeSQLExecutionRollbackResponse{}, err
	}
	return model.ChangeSQLExecutionRollbackResponse{
		Execution: execItem,
		Rollback: model.SQLExecRollbackTelemetry{
			RollbackTable:       rbCtx.Plan.DatabaseName,
			SourceType:          rbCtx.Execution.RecoveryCoords.FlashbackPlan.SourceType,
			FlashbackPlanSHA256: expectedSHA,
			RolledBackAtUTC:     s.clock.Now().UTC().Format(time.RFC3339Nano),
		},
	}, nil
}

func validateLiveRollbackTargetAndCred(rbCtx *SQLExecRollbackContext) error {
	if !rbCtx.Credential.Enabled ||
		rbCtx.LiveResource.Archived ||
		rbCtx.LiveResource.ResourceType != "database_instance" ||
		!strings.EqualFold(strings.TrimSpace(rbCtx.LiveResource.ProfileHost), strings.TrimSpace(rbCtx.Credential.BoundHost)) ||
		rbCtx.LiveResource.ProfilePort != rbCtx.Credential.BoundPort ||
		(rbCtx.Execution.ExecCredentialPolicyVersion > 0 && rbCtx.Credential.PolicyVersion != rbCtx.Execution.ExecCredentialPolicyVersion) ||
		(rbCtx.LiveResource.EnvironmentTier != "" && rbCtx.Plan.TargetEnvironmentTier != "" && !strings.EqualFold(rbCtx.LiveResource.EnvironmentTier, rbCtx.Plan.TargetEnvironmentTier)) ||
		(rbCtx.Credential.ResourceID > 0 && rbCtx.Plan.TargetResourceID > 0 && rbCtx.Credential.ResourceID != rbCtx.Plan.TargetResourceID) ||
		(len(rbCtx.Credential.AllowedDatabases) > 0 && rbCtx.Plan.DatabaseName != "" && !containsFold(rbCtx.Credential.AllowedDatabases, rbCtx.Plan.DatabaseName)) ||
		(len(rbCtx.Credential.AllowedModes) > 0 && rbCtx.Plan.ExecutionMode != "" && !containsFold(rbCtx.Credential.AllowedModes, rbCtx.Plan.ExecutionMode)) {
		return ErrSQLExecPlanMismatch
	}
	return nil
}

func (s *SQLExecService) verifyStepUpIfRequired(
	ctx context.Context,
	userID uint64,
	parentTier *string,
	targetTier string,
	totpCode string,
) (string, error) {
	isProd := isProdOrGlobalTierPair(parentTier, targetTier)
	requireTOTP := isProd || strings.TrimSpace(totpCode) != ""
	if !requireTOTP {
		return generateSQLExecNonProdProofRef()
	}
	if s.stepUp == nil {
		return "", ErrSQLExecStepUpRequired
	}
	proof, err := s.stepUp.VerifyStepUpTOTP(ctx, userID, totpCode)
	if err != nil {
		if errors.Is(err, ErrDBRemediationStepUpRequired) {
			return "", ErrSQLExecStepUpRequired
		}
		return "", err
	}
	return proof, nil
}

// isProdOrGlobalTierPair returns true whenever the parent change scope is
// global (nil/empty) or production, OR the target resource tier is unknown or
// production. Matches repository isProdOrGlobalTier on both dimensions so a
// global change targeting a staging resource always requires real Step-Up TOTP.
func isProdOrGlobalTierPair(parentTier *string, targetTier string) bool {
	if parentTier == nil {
		return true
	}
	pt := strings.ToLower(strings.TrimSpace(*parentTier))
	if pt == "" || pt == model.EnvironmentTierProduction {
		return true
	}
	tt := strings.ToLower(strings.TrimSpace(targetTier))
	return tt == "" || tt == model.EnvironmentTierProduction
}

func isProductionOrUnknownTier(parentTier *string, targetTier string) bool {
	tt := strings.ToLower(strings.TrimSpace(targetTier))
	if tt == "" || tt == model.EnvironmentTierProduction {
		return true
	}
	if parentTier != nil {
		pt := strings.ToLower(strings.TrimSpace(*parentTier))
		if pt == "" || pt == model.EnvironmentTierProduction {
			return true
		}
	}
	return false
}

func generateSQLExecNonProdProofRef() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return "nonprod:" + hex.EncodeToString(buf[:]), nil
}
