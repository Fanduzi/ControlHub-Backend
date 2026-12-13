package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

// SQLExecStepUpVerifier verifies single-use RFC 6238 step-up TOTP codes for
// production SQL change execution admission and reconciliation.
type SQLExecStepUpVerifier interface {
	VerifyStepUpTOTP(ctx context.Context, userID uint64, code string) (string, error)
	IsUserMFAEnabled(ctx context.Context, userID uint64) (bool, error)
}

// SQLExecService orchestrates governed managed SQL execution admission, status
// inspection, and audited admin reconciliation of ambiguous ('unknown') runs.
type SQLExecService struct {
	repo   SQLExecRepository
	stepUp SQLExecStepUpVerifier
	clock  Clock
}

// NewSQLExecService constructs a SQLExecService.
func NewSQLExecService(repo SQLExecRepository, stepUp SQLExecStepUpVerifier, clock Clock) *SQLExecService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &SQLExecService{
		repo:   repo,
		stepUp: stepUp,
		clock:  clock,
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
