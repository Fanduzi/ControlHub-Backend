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
	if preflight.TargetEnvironmentTier != "" {
		tTier := preflight.TargetEnvironmentTier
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

	stepUpProof, err := s.verifyStepUpIfRequired(ctx, actor.ID, preflight.ParentEnvironmentTier, preflight.TargetEnvironmentTier, req.TOTPCode)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}

	return s.repo.AdmitExecutionWithAudit(ctx, actor, changeID, req, stepUpProof)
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

	return s.repo.ReconcileUnknownExecutionWithAudit(ctx, actor, changeID, finalOutcome, note, stepUpProof)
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
		if req.BatchSize != nil && (*req.BatchSize < model.MinSQLExecBatchSize || *req.BatchSize > model.MaxSQLExecBatchSize) {
			return model.ChangeSQLExecution{}, fmt.Errorf("%w: batchSize must be between %d and %d", ErrValidationFailed, model.MinSQLExecBatchSize, model.MaxSQLExecBatchSize)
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

	return s.repo.ControlExecutionWithAudit(ctx, actor, changeID, req)
}

// RollbackExecution executes governed CAS drift-safe target-local rollback for
// a PostgreSQL dml_batched execution that captured _controlhub_rollback.rb_<key>.
// Enforces fresh non-viewer operator session, live AccessScope, production
// Step-Up TOTP, and live freeze checks before touching the target database.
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
	if err := RequireMFAForProductionTier(ctx, rbCtx.ParentEnvironmentTier); err != nil {
		return model.ChangeSQLExecutionRollbackResponse{}, err
	}
	if rbCtx.TargetEnvironmentTier != "" {
		tTier := rbCtx.TargetEnvironmentTier
		if err := RequireMFAForProductionTier(ctx, &tTier); err != nil {
			return model.ChangeSQLExecutionRollbackResponse{}, err
		}
	}

	switch rbCtx.Execution.Status {
	case model.SQLExecStatusSucceeded, model.SQLExecStatusCancelled, model.SQLExecStatusFailed:
	default:
		return model.ChangeSQLExecutionRollbackResponse{}, ErrSQLExecInvalidState
	}
	if rbCtx.Execution.Engine != model.DBExecEnginePostgreSQL ||
		rbCtx.Execution.ExecutionMode != model.SQLExecModeDMLBatched ||
		rbCtx.Execution.RecoveryCoords == nil ||
		rbCtx.Execution.RecoveryCoords.PGRollbackSchema != model.PGRollbackSchemaName ||
		!model.IsValidPGRollbackTableName(rbCtx.Execution.RecoveryCoords.PGRollbackTable) ||
		len(rbCtx.Plan.RenderedSteps) == 0 {
		return model.ChangeSQLExecutionRollbackResponse{}, ErrSQLExecRollbackUnavailable
	}

	if !rbCtx.Credential.Enabled ||
		rbCtx.LiveResource.Archived ||
		rbCtx.LiveResource.ResourceType != "database_instance" ||
		!strings.EqualFold(strings.TrimSpace(rbCtx.LiveResource.ProfileHost), strings.TrimSpace(rbCtx.Credential.BoundHost)) ||
		rbCtx.LiveResource.ProfilePort != rbCtx.Credential.BoundPort {
		return model.ChangeSQLExecutionRollbackResponse{}, ErrSQLExecPlanMismatch
	}
	if len(rbCtx.BlockingFreezes) > 0 {
		return model.ChangeSQLExecutionRollbackResponse{}, ErrChangeFreezeActive
	}

	stepUpProof, err := s.verifyStepUpIfRequired(ctx, actor.ID, rbCtx.ParentEnvironmentTier, rbCtx.TargetEnvironmentTier, req.TOTPCode)
	if err != nil {
		return model.ChangeSQLExecutionRollbackResponse{}, err
	}

	rawDSN, err := s.keyring.DecryptContext(ctx, DBExecCredentialAAD(rbCtx.Credential.SecretRef), rbCtx.Credential.DSNCiphertext)
	if err != nil {
		return model.ChangeSQLExecutionRollbackResponse{}, errors.New("failed to decrypt execution credential")
	}

	policy := sqlexec.DSNPolicy{
		IsProduction:    s.cfg.IsProduction,
		SSRF:            s.cfg.SSRFPolicy(),
		AllowUnixSocket: s.cfg.AllowUnixSocket,
		ConnectTimeout:  5 * time.Second,
	}
	pin := sqlexec.TargetPin{
		Host: strings.TrimSpace(rbCtx.Credential.BoundHost),
		Port: rbCtx.Credential.BoundPort,
	}

	res := s.rollbackFn(ctx, rawDSN, policy, pin, rbCtx.Plan.RenderedSteps[0], *rbCtx.Execution.RecoveryCoords, rbCtx.Plan.Bounds)
	if res.ErrorCode == model.SQLExecErrRollbackUnavailable {
		return model.ChangeSQLExecutionRollbackResponse{}, fmt.Errorf("%w: %s", ErrSQLExecRollbackUnavailable, res.ErrorSummary)
	}

	updatedExec, err := s.repo.FinalizeRollbackWithAudit(ctx, actor, SQLExecRollbackFinalizeInput{
		ExecutionID:     rbCtx.Execution.ID,
		ChangeRequestID: rbCtx.Change.ID,
		Outcome:         string(res.Outcome),
		Telemetry:       res.Telemetry,
		ErrorCode:       res.ErrorCode,
		ErrorSummary:    res.ErrorSummary,
		Reason:          reason,
		StepUpProofRef:  stepUpProof,
		Now:             s.clock.Now().UTC().Truncate(time.Microsecond),
	})
	if err != nil {
		return model.ChangeSQLExecutionRollbackResponse{}, err
	}
	if res.Outcome == sqlexec.ExecOutcomeFailed {
		return model.ChangeSQLExecutionRollbackResponse{}, fmt.Errorf("%w: %s", ErrDBExecCredentialUnreachable, res.ErrorSummary)
	}
	return model.ChangeSQLExecutionRollbackResponse{
		Execution: updatedExec,
		Rollback:  res.Telemetry,
	}, nil
}

func (s *SQLExecService) verifyStepUpIfRequired(
	ctx context.Context,
	userID uint64,
	parentTier *string,
	targetTier string,
	totpCode string,
) (string, error) {
	isProd := isProductionOrUnknownTier(parentTier, targetTier)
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
