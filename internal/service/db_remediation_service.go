package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

func canExecuteSoftRemediation(actor AuthenticatedUser) bool {
	if actor.ID == 0 {
		return false
	}
	if actor.Role == "admin" {
		return true
	}
	return actor.Role == "editor" &&
		actor.AccessMode != model.AccessModeScoped &&
		actor.AccessScope.Unrestricted &&
		!actor.AccessScope.IsRestricted()
}

func canExecuteHardRemediation(actor AuthenticatedUser) bool {
	return actor.ID > 0 && actor.Role == "admin"
}

func (s *DBDiagnosticsService) buildCollectOptions(target model.DBDiagTarget) dbdiag.CollectOptions {
	return dbdiag.CollectOptions{
		TiCDCConfig:            target.TiCDCConfig,
		TiCDCBearerToken:       s.cfg.TiCDCBearerToken,
		BinlogServerConfig:     target.BinlogServerConfig,
		BinlogServerAuthToken:  s.cfg.BinlogServerAuthToken,
		BinlogServerAuthHeader: s.cfg.BinlogServerAuthHeader,
	}
}

func (s *DBDiagnosticsService) recordPollMetric(engine, outcome string, duration time.Duration) {
	if s != nil && s.metrics != nil {
		s.metrics.RecordDBDiagPoll(engine, outcome, duration)
	}
}

func (s *DBDiagnosticsService) recordRemediationMetric(engine, actionKind, outcome string) {
	if s != nil && s.metrics != nil {
		s.metrics.RecordDBRemediation(engine, actionKind, outcome)
	}
}

func (s *DBDiagnosticsService) recordRemediationFinalizationFailure(engine, phase string) {
	if s != nil && s.metrics != nil {
		s.metrics.RecordDBRemediationFinalizationFailure(engine, phase)
	}
}

func resolveIdempotentReplay(
	existing model.DBRemediationAction,
	resourceID uint64,
	actionKind string,
	handleSHA string,
) (model.DBRemediationAction, error) {
	if existing.ResourceID != resourceID ||
		existing.ActionKind != actionKind ||
		existing.ObservationHandleSHA256 == "" ||
		handleSHA == "" ||
		existing.ObservationHandleSHA256 != handleSHA {
		return model.DBRemediationAction{}, fmt.Errorf("%w: idempotencyKey already used for a different target, action, or observation handle", ErrConflict)
	}
	return mapRemediationOutcomeResponse(existing, nil)
}

func mapRemediationOutcomeResponse(act model.DBRemediationAction, execErr error) (model.DBRemediationAction, error) {
	switch act.Status {
	case model.DBRemStatusIntentCommitted:
		return act, fmt.Errorf("%w: remediation intent %s is currently in progress", ErrConflict, act.ActionKey)
	case model.DBRemStatusRejectedStale:
		return act, ErrDBSessionChanged
	case model.DBRemStatusNotFound:
		return act, ErrDBRemediationNotFound
	case model.DBRemStatusFailed:
		if act.OutcomeCode != nil {
			switch strings.TrimSpace(*act.OutcomeCode) {
			case "rate_limited":
				return act, ErrQueryRateLimited
			case "db_diag_unreachable":
				return act, ErrDBDiagUnreachable
			}
		}
	}
	if execErr != nil {
		if errors.Is(execErr, dbdiag.ErrDSNHostPortMismatch) {
			return act, ErrDBDiagTargetDrift
		}
		if errors.Is(execErr, dbdiag.ErrTargetUnreachable) && act.Status == model.DBRemStatusFailed {
			return act, ErrDBDiagUnreachable
		}
	}
	return act, nil
}

// ExecuteRemediation performs a governed two-phase database session cancel or
// termination:
//   - Validates RBAC (soft cancel: admin + global editor; hard terminate:
//     admin-only + fail-closed AllowHardTerminate=true).
//   - Verifies idempotency per (actor_user_id, idempotency_key).
//   - Verifies live CMDB endpoint pin, dedicated remediation_kill credential,
//     single-use sealed observationHandle, and single-use Step-Up TOTP
//     (unconditionally required on production or unknown tier).
//   - Phase 1 TX: commits durable intent_committed ledger row BEFORE touching
//     the target DB.
//   - Phase 2: opens a dedicated remediation_kill connection strictly outside
//     control-plane TX, verifies live session identity, and signals target DB.
//   - Phase 3 TX: updates ledger status and atomically emits sanitized
//     audit_events and ops_event_outbox (db.remediation.executed) with zero
//     free-form reason or SQL.
func (s *DBDiagnosticsService) ExecuteRemediation(
	ctx context.Context,
	actor AuthenticatedUser,
	resourceID uint64,
	req model.DBRemediationCreateRequest,
) (model.DBRemediationAction, error) {
	if resourceID == 0 {
		return model.DBRemediationAction{}, fmt.Errorf("%w: database id must be positive", ErrValidationFailed)
	}
	if s.keyring == nil {
		return model.DBRemediationAction{}, errors.New("credential vault keyring is not configured")
	}
	if s.remRepo == nil {
		return model.DBRemediationAction{}, errors.New("database remediation repository is not configured")
	}

	actionKind, err := model.ValidateDBRemediationActionKind(req.ActionKind)
	if err != nil {
		return model.DBRemediationAction{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	reason, err := model.ValidateDBRemediationReason(req.Reason)
	if err != nil {
		return model.DBRemediationAction{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	idempotencyKey, err := model.ValidateDBRemediationIdempotencyKey(req.IdempotencyKey)
	if err != nil {
		return model.DBRemediationAction{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	// Enforce RBAC and deployment-level hard-terminate policy BEFORE checking
	// target state or consuming handles/TOTP.
	if !canExecuteSoftRemediation(actor) {
		return model.DBRemediationAction{}, ErrDBRemediationForbidden
	}
	if model.IsHardTerminateAction(actionKind) {
		if !canExecuteHardRemediation(actor) {
			return model.DBRemediationAction{}, ErrDBRemediationForbidden
		}
		if !s.cfg.AllowHardTerminate {
			return model.DBRemediationAction{}, ErrDBRemediationActionDisabled
		}
	}

	handleSHA := hashObservationHandle(req.ObservationHandle)
	if handleSHA == "" {
		return model.DBRemediationAction{}, ErrDBRemediationHandleInvalid
	}

	// Idempotent replay lookup per (actor_user_id, idempotency_key) BEFORE
	// consuming Step-Up TOTP. Both fresh requests and replays share the exact
	// same response mapping policy (including 409/404/in-progress conflicts).
	if existing, err := s.remRepo.GetRemediationByActorIdempotency(ctx, actor.ID, idempotencyKey); err != nil {
		return model.DBRemediationAction{}, err
	} else if existing != nil {
		return resolveIdempotentReplay(*existing, resourceID, actionKind, handleSHA)
	}

	state, err := s.repo.GetTargetWithLiveStateByResourceID(ctx, resourceID)
	if err != nil {
		return model.DBRemediationAction{}, err
	}
	if state == nil || state.OutOfScope {
		return model.DBRemediationAction{}, ErrDBDiagTargetNotFound
	}

	// Live CMDB endpoint pin verification.
	if state.Live.Archived ||
		state.Live.ResourceType != "database_instance" ||
		strings.TrimSpace(state.Live.ProfileHost) == "" ||
		state.Live.ProfilePort < 1 || state.Live.ProfilePort > 65535 ||
		!strings.EqualFold(strings.TrimSpace(state.Live.ProfileHost), strings.TrimSpace(state.Target.BoundHost)) ||
		state.Live.ProfilePort != state.Target.BoundPort {
		return model.DBRemediationAction{}, ErrDBDiagTargetDrift
	}
	if !state.Target.Enabled {
		return model.DBRemediationAction{}, fmt.Errorf("%w: database diagnostic target is disabled", ErrDBDiagTargetUnsupported)
	}
	if model.EngineForRemediationAction(actionKind) != state.Target.Engine {
		return model.DBRemediationAction{}, fmt.Errorf("%w: actionKind %s is incompatible with target engine %s", ErrValidationFailed, actionKind, state.Target.Engine)
	}
	if state.Target.RemediationCredentialID == nil || state.RemCred == nil {
		return model.DBRemediationAction{}, fmt.Errorf("%w: target has no bound remediation_kill credential", ErrDBDiagTargetUnsupported)
	}
	if state.RemCred.CredentialKind != model.DBDiagCredKindRemediationKill || state.RemCred.Engine != state.Target.Engine {
		return model.DBRemediationAction{}, fmt.Errorf("%w: bound remediation credential has invalid kind or engine", ErrDBDiagTargetUnsupported)
	}

	now := s.clock.Now().UTC()
	// Verify sealed stateless observation handle BEFORE consuming Step-Up TOTP
	// so invalid/expired handles never burn a valid 30s TOTP step.
	handle, handleSHA, err := unsealAndVerifyObservationHandle(ctx, s.keyring, req.ObservationHandle, actor.ID, state.Target, now)
	if err != nil {
		return model.DBRemediationAction{}, ErrDBRemediationHandleInvalid
	}

	// Enforce Step-Up TOTP:
	// - Unconditionally required on production or missing/unknown tier (fail-closed).
	// - On explicit non-production targets, required if actor has MFA enabled,
	//   global security policy requires MFA for actor's role, or totpCode was supplied.
	tier := strings.TrimSpace(state.Live.EnvironmentTier)
	isProd := tier == "" || tier == model.EnvironmentTierProduction
	requireTOTP := isProd || actor.SecurityPolicy.RequiresMFAForRole(actor.Role) || strings.TrimSpace(req.TOTPCode) != ""
	if !requireTOTP && s.stepUp != nil {
		mfaEnabled, mErr := s.stepUp.IsUserMFAEnabled(ctx, actor.ID)
		if mErr != nil {
			return model.DBRemediationAction{}, mErr
		}
		if mfaEnabled {
			requireTOTP = true
		}
	}

	var stepUpProofRef string
	if requireTOTP {
		if s.stepUp == nil {
			return model.DBRemediationAction{}, ErrDBRemediationStepUpRequired
		}
		proof, sErr := s.stepUp.VerifyStepUpTOTP(ctx, actor.ID, req.TOTPCode)
		if sErr != nil {
			return model.DBRemediationAction{}, sErr
		}
		stepUpProofRef = proof
	} else {
		nonce, nErr := generateNonProdProofRef()
		if nErr != nil {
			return model.DBRemediationAction{}, errors.New("failed to generate remediation proof reference")
		}
		stepUpProofRef = nonce
	}

	// Decrypt dedicated remediation_kill credential (NEVER diag_credential_id).
	remDSN, err := s.keyring.DecryptContext(ctx, DBDiagCredentialAAD(state.RemCred.CredentialKind, state.RemCred.SecretRef), state.RemCred.DSNCiphertext)
	if err != nil {
		return model.DBRemediationAction{}, errors.New("failed to decrypt remediation credential")
	}
	pin := dbdiag.TargetPin{Host: state.Live.ProfileHost, Port: state.Live.ProfilePort}
	if err := dbdiag.ValidateDiagnosticDSN(state.Target.Engine, remDSN, s.dsnPolicy(dbDiagProdTimeout), &pin); err != nil {
		return model.DBRemediationAction{}, mapDSNValidationError(err)
	}

	fp := handle.ToFingerprint()
	fpBytes, err := json.Marshal(fp)
	if err != nil {
		return model.DBRemediationAction{}, fmt.Errorf("marshal remediation fingerprint: %w", err)
	}

	var envIDPtr *uint64
	if state.Live.EnvironmentID > 0 {
		v := state.Live.EnvironmentID
		envIDPtr = &v
	}

	// Phase 1 (Control-Plane TX): commit durable intent_committed row and mark
	// observation_handle_sha256 consumed BEFORE opening target DB connection.
	// ONLY the caller that receives created==true owns Phase 2 dispatch.
	committed, created, err := s.remRepo.CommitRemediationIntent(ctx, DBRemediationCommitInput{
		ActorUserID:             actor.ID,
		IdempotencyKey:          idempotencyKey,
		ResourceID:              state.Target.ResourceID,
		ExpectedGeneration:      state.Target.TargetGeneration,
		ExpectedTargetVersion:   state.Target.Version,
		ScopeEnvironmentID:      envIDPtr,
		ScopeOwnerID:            state.Live.OwnerID,
		OwningTeamID:            state.Live.OwningTeamID,
		Engine:                  state.Target.Engine,
		ActionKind:              actionKind,
		TargetSessionRef:        handle.SessionID,
		ObservationHandleSHA256: handleSHA,
		FingerprintJSON:         string(fpBytes),
		Reason:                  reason,
		StepUpProofRef:          stepUpProofRef,
		LinkedIncidentID:        req.LinkedIncidentID,
		Now:                     now,
	})
	if err != nil {
		return model.DBRemediationAction{}, err
	}
	if !created {
		return resolveIdempotentReplay(committed, resourceID, actionKind, handleSHA)
	}

	// Phase 2 (Target DB Direct Signal — strictly outside control-plane TX).
	release, slotErr := s.acquireTargetSlot(resourceID)
	if slotErr != nil {
		finalized, finErr := s.finalizeRemediationDurable(ctx, committed, state, model.DBRemStatusFailed, "rate_limited", "remediation concurrency limit exceeded")
		if finErr != nil {
			s.recordRemediationFinalizationFailure(state.Target.Engine, "pre_dispatch")
			return committed, fmt.Errorf("remediation %s rate limited before dispatch and finalization failed: %w", committed.ActionKey, finErr)
		}
		s.recordRemediationMetric(state.Target.Engine, actionKind, finalized.Status)
		return finalized, slotErr
	}
	timeout := dbDiagNonProdTimeout
	if isProd {
		timeout = dbDiagProdTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	outcome, execErr := s.collector.ExecuteRemediation(execCtx, remDSN, s.dsnPolicy(dbDiagProdTimeout), pin, dbdiag.RemediationInput{
		Engine:           state.Target.Engine,
		ActionKind:       actionKind,
		TargetSessionRef: handle.SessionID,
		Fingerprint:      fp,
	})
	cancel()
	release()

	status := outcome.Status
	outcomeCode := outcome.OutcomeCode
	outcomeSummary := outcome.OutcomeSummary
	if status == "" {
		status = model.DBRemStatusFailed
	}
	if outcomeCode == "" {
		outcomeCode = "db_remediation_failed"
	}
	if outcomeSummary == "" {
		outcomeSummary = "database remediation execution completed"
	}

	// Phase 3 (Control-Plane TX): finalize ledger + atomic audit_events + atomic
	// ops_event_outbox (db.remediation.executed).
	finalized, finErr := s.finalizeRemediationDurable(ctx, committed, state, status, outcomeCode, outcomeSummary)
	if finErr != nil {
		// Never suppress outcome telemetry when Phase 2 already dispatched.
		s.recordRemediationMetric(state.Target.Engine, actionKind, status)
		s.recordRemediationFinalizationFailure(state.Target.Engine, "post_dispatch")
		return committed, fmt.Errorf("remediation %s dispatched (outcome=%s) but ledger finalization failed: %w", committed.ActionKey, status, finErr)
	}
	s.recordRemediationMetric(state.Target.Engine, actionKind, finalized.Status)

	return mapRemediationOutcomeResponse(finalized, execErr)
}

func (s *DBDiagnosticsService) finalizeRemediationDurable(
	ctx context.Context,
	committed model.DBRemediationAction,
	state *DBDiagTargetWithLiveState,
	status, outcomeCode, outcomeSummary string,
) (model.DBRemediationAction, error) {
	finCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return s.remRepo.FinalizeRemediationWithAuditAndOutbox(finCtx, DBRemediationFinalizeInput{
		ActionID:       committed.ID,
		ActorUserID:    committed.ActorUserID,
		ResourceID:     committed.ResourceID,
		OwningTeamID:   state.Live.OwningTeamID,
		Engine:         committed.Engine,
		ActionKind:     committed.ActionKind,
		Status:         status,
		OutcomeCode:    outcomeCode,
		OutcomeSummary: outcomeSummary,
		Now:            s.clock.Now().UTC(),
	})
}

// ListRemediations returns paginated governed remediation actions scoped to the
// target's current binding generation, enforcing live AccessScope (404 out of
// scope) and fail-closed production MFA.
func (s *DBDiagnosticsService) ListRemediations(
	ctx context.Context,
	actor AuthenticatedUser,
	resourceID uint64,
	page, pageSize int,
) (model.DBRemediationListResponse, error) {
	if resourceID == 0 {
		return model.DBRemediationListResponse{}, fmt.Errorf("%w: database id must be positive", ErrValidationFailed)
	}
	if s.remRepo == nil {
		return model.DBRemediationListResponse{}, errors.New("database remediation repository is not configured")
	}
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}

	state, err := s.repo.GetTargetWithLiveStateByResourceID(ctx, resourceID)
	if err != nil {
		return model.DBRemediationListResponse{}, err
	}
	if state == nil || state.OutOfScope {
		return model.DBRemediationListResponse{}, ErrDBDiagTargetNotFound
	}
	tier := strings.TrimSpace(state.Live.EnvironmentTier)
	if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DBRemediationListResponse{}, err
	}

	items, total, err := s.remRepo.ListRemediations(ctx, state.Target.ResourceID, state.Target.TargetGeneration, page, pageSize)
	if err != nil {
		return model.DBRemediationListResponse{}, err
	}
	if items == nil {
		items = []model.DBRemediationAction{}
	}
	redacted := !canViewWholeInstanceSessionDetail(actor)
	if redacted {
		for i := range items {
			items[i] = model.RedactRemediationActionForScopedViewer(items[i])
		}
	}
	return model.DBRemediationListResponse{
		ResourceID:            state.Target.ResourceID,
		TargetGeneration:      state.Target.TargetGeneration,
		DetailRedactedByScope: redacted,
		Items:                 items,
		PageInfo:              model.NewPageInfo(page, pageSize, total),
	}, nil
}

func generateNonProdProofRef() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "nonprod:" + hex.EncodeToString(raw[:]), nil
}
