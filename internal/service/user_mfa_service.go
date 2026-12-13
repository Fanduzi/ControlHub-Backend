package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/totp"
)

const defaultTOTPIssuer = "ControlHub"

var (
	// ErrMFAAlreadyEnabled indicates an enrollment attempt while TOTP MFA is already enabled.
	ErrMFAAlreadyEnabled = errors.New("two-factor authentication is already enabled")
	// ErrMFANotEnrolled indicates a verify attempt without a pending TOTP enrollment.
	ErrMFANotEnrolled = errors.New("two-factor authentication enrollment not found")
	// ErrMFANotEnabled indicates a disable attempt while TOTP MFA is not enabled.
	ErrMFANotEnabled = errors.New("two-factor authentication is not enabled")
)

// UserMFATOTPStore defines durable atomic persistence for encrypted TOTP
// enrollments, replay steps, one-time recovery codes, and MFA lifecycle audits.
type UserMFATOTPStore interface {
	GetByUserID(ctx context.Context, userID uint64) (*model.UserMFATOTPRecord, error)
	CountUnusedRecoveryCodes(ctx context.Context, userID uint64) (int, error)
	UpsertPendingEnrollment(ctx context.Context, userID uint64, secretCiphertext string, now time.Time) (model.UserMFATOTPRecord, error)
	EnableWithAudit(ctx context.Context, userID uint64, matchedStep int64, recoveryCodeHashes []string, now time.Time) (model.UserMFATOTPRecord, error)
	RegenerateRecoveryCodesWithAudit(ctx context.Context, userID uint64, matchedStep int64, recoveryCodeHashes []string, now time.Time) (int, error)
	ConsumeStepUpStep(ctx context.Context, userID uint64, matchedStep int64) (bool, error)
	DisableWithAudit(ctx context.Context, userID uint64) error
	AdminResetMFAWithAudit(ctx context.Context, adminUserID, targetUserID uint64) error
}

// UserMFAPasswordReader loads one operator's durable account status and password
// hash for verifying currentPassword before disabling TOTP MFA.
type UserMFAPasswordReader interface {
	FindManagedUserByID(ctx context.Context, userID uint64) (*model.ManagedUser, string, error)
}

// UserMFASecurityPolicyReader loads the live singleton security policy so
// Disable refuses to turn off MFA when required for the actor's role (M8).
type UserMFASecurityPolicyReader interface {
	GetSecurityPolicy(ctx context.Context) (model.SecurityPolicy, error)
}

// UserMFAService orchestrates self-service RFC 6238 TOTP MFA enrollment,
// verification, disablement, and administrator recovery resets.
type UserMFAService struct {
	store   UserMFATOTPStore
	users   UserMFAPasswordReader
	policy  UserMFASecurityPolicyReader
	auth    *AuthService
	keyring *credvault.Keyring
	clock   Clock
	issuer  string
}

// NewUserMFAService constructs a UserMFAService backed by store, users, auth,
// and an AES-256-GCM keyring.
func NewUserMFAService(
	store UserMFATOTPStore,
	users UserMFAPasswordReader,
	auth *AuthService,
	keyring *credvault.Keyring,
	clock Clock,
) *UserMFAService {
	if clock == nil {
		clock = wallClock{}
	}
	return &UserMFAService{
		store:   store,
		users:   users,
		auth:    auth,
		keyring: keyring,
		clock:   clock,
		issuer:  defaultTOTPIssuer,
	}
}

// WithClock overrides the clock used for TOTP verification and enrollment timestamps.
func (s *UserMFAService) WithClock(clock Clock) *UserMFAService {
	if s != nil && clock != nil {
		s.clock = clock
	}
	return s
}

// WithSecurityPolicyReader attaches the live workspace security policy reader
// used by Disable to reject turning off MFA when required by policy (M8).
func (s *UserMFAService) WithSecurityPolicyReader(reader UserMFASecurityPolicyReader) *UserMFAService {
	if s != nil {
		s.policy = reader
	}
	return s
}

// MFATOTPAAD returns the domain-separated Vault GCM AAD for user_mfa_totp seeds.
func MFATOTPAAD(userID uint64) string {
	return fmt.Sprintf("mfa-totp:%d", userID)
}

func mfaTOTPAAD(userID uint64) string {
	return MFATOTPAAD(userID)
}

// Status returns the caller's TOTP MFA enrollment state without ever returning
// the secret or ciphertext.
func (s *UserMFAService) Status(ctx context.Context, actor AuthenticatedUser) (model.UserMFATOTPStatusResponse, error) {
	if actor.ID == 0 {
		return model.UserMFATOTPStatusResponse{}, fmt.Errorf("%w: invalid actor identity", ErrValidationFailed)
	}
	rec, err := s.store.GetByUserID(ctx, actor.ID)
	if err != nil {
		return model.UserMFATOTPStatusResponse{}, err
	}
	if rec == nil {
		return model.UserMFATOTPStatusResponse{
			Enabled:                false,
			EnrolledAt:             nil,
			VerifiedAt:             nil,
			RecoveryCodesRemaining: 0,
		}, nil
	}
	enrolled := rec.EnrolledAt.UTC()
	var verified *time.Time
	if rec.VerifiedAt != nil {
		v := rec.VerifiedAt.UTC()
		verified = &v
	}
	remaining := 0
	if rec.Enabled {
		cnt, err := s.store.CountUnusedRecoveryCodes(ctx, actor.ID)
		if err != nil {
			return model.UserMFATOTPStatusResponse{}, err
		}
		remaining = cnt
	}
	return model.UserMFATOTPStatusResponse{
		Enabled:                rec.Enabled,
		EnrolledAt:             &enrolled,
		VerifiedAt:             verified,
		RecoveryCodesRemaining: remaining,
	}, nil
}

// Enroll generates a fresh 160-bit TOTP secret, seals it at rest under an AAD
// bound to "mfa-totp:<userID>", stores a pending (enabled=0) enrollment, and
// returns the one-time secret + otpauth:// URI. Refuses if already enabled.
func (s *UserMFAService) Enroll(ctx context.Context, actor AuthenticatedUser) (model.UserMFATOTPEnrollResponse, error) {
	if actor.ID == 0 {
		return model.UserMFATOTPEnrollResponse{}, fmt.Errorf("%w: invalid actor identity", ErrValidationFailed)
	}
	if s.keyring == nil {
		return model.UserMFATOTPEnrollResponse{}, errors.New("credential vault keyring is not configured")
	}

	secret, err := totp.GenerateSecret()
	if err != nil {
		return model.UserMFATOTPEnrollResponse{}, err
	}
	ciphertext, _, err := s.keyring.Encrypt(mfaTOTPAAD(actor.ID), secret)
	if err != nil {
		return model.UserMFATOTPEnrollResponse{}, errors.New("failed to encrypt mfa secret")
	}

	now := s.now().UTC()
	rec, err := s.store.UpsertPendingEnrollment(ctx, actor.ID, ciphertext, now)
	if err != nil {
		if errors.Is(err, ErrMFAAlreadyEnabled) {
			return model.UserMFATOTPEnrollResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		return model.UserMFATOTPEnrollResponse{}, err
	}

	account := strings.TrimSpace(actor.Email)
	if account == "" && s.users != nil {
		if u, _, uErr := s.users.FindManagedUserByID(ctx, actor.ID); uErr == nil && u != nil {
			account = strings.TrimSpace(u.Email)
		}
	}
	if account == "" {
		account = fmt.Sprintf("user-%d", actor.ID)
	}

	return model.UserMFATOTPEnrollResponse{
		Secret:     secret,
		OTPAuthURL: totp.BuildOTPAuthURL(s.issuer, account, secret),
		Issuer:     s.issuer,
		Account:    account,
		EnrolledAt: rec.EnrolledAt.UTC(),
	}, nil
}

// VerifyAndEnable checks a 6-digit TOTP code against the caller's pending
// enrollment, enables TOTP MFA, atomically stores 8 fresh HMAC-SHA256 hashed
// one-time recovery codes, records last_used_step to block immediate replay,
// and writes an atomic auth.mfa.enabled audit event.
func (s *UserMFAService) VerifyAndEnable(
	ctx context.Context,
	actor AuthenticatedUser,
	req model.UserMFATOTPVerifyRequest,
) (model.UserMFATOTPVerifyResponse, error) {
	if actor.ID == 0 {
		return model.UserMFATOTPVerifyResponse{}, fmt.Errorf("%w: invalid actor identity", ErrValidationFailed)
	}
	code, err := validateTOTPCodeFormat(req.Code)
	if err != nil {
		return model.UserMFATOTPVerifyResponse{}, err
	}
	if s.keyring == nil {
		return model.UserMFATOTPVerifyResponse{}, errors.New("credential vault keyring is not configured")
	}

	rec, err := s.store.GetByUserID(ctx, actor.ID)
	if err != nil {
		return model.UserMFATOTPVerifyResponse{}, err
	}
	if rec == nil {
		return model.UserMFATOTPVerifyResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, ErrMFANotEnrolled)
	}
	if rec.Enabled {
		return model.UserMFATOTPVerifyResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, ErrMFAAlreadyEnabled)
	}

	secret, err := s.keyring.Decrypt(mfaTOTPAAD(actor.ID), rec.SecretCiphertext)
	if err != nil {
		return model.UserMFATOTPVerifyResponse{}, errors.New("failed to decrypt mfa secret")
	}

	now := s.now().UTC()
	matchedStep, ok, err := totp.VerifyCode(secret, code, now, rec.LastUsedStep)
	if err != nil {
		return model.UserMFATOTPVerifyResponse{}, errors.New("failed to verify mfa code")
	}
	if !ok {
		return model.UserMFATOTPVerifyResponse{}, ErrInvalidMFACode
	}

	recoveryCodes, recoveryHashes, err := s.generateAndHashRecoveryCodes(actor.ID)
	if err != nil {
		return model.UserMFATOTPVerifyResponse{}, err
	}

	enabledRec, err := s.store.EnableWithAudit(ctx, actor.ID, matchedStep, recoveryHashes, now)
	if err != nil {
		if errors.Is(err, ErrMFAAlreadyEnabled) || errors.Is(err, ErrMFANotEnrolled) {
			return model.UserMFATOTPVerifyResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		return model.UserMFATOTPVerifyResponse{}, err
	}

	enrolled := enabledRec.EnrolledAt.UTC()
	var verified *time.Time
	if enabledRec.VerifiedAt != nil {
		v := enabledRec.VerifiedAt.UTC()
		verified = &v
	}
	return model.UserMFATOTPVerifyResponse{
		Enabled:                enabledRec.Enabled,
		EnrolledAt:             &enrolled,
		VerifiedAt:             verified,
		RecoveryCodesRemaining: len(recoveryCodes),
		RecoveryCodes:          recoveryCodes,
	}, nil
}

// RegenerateRecoveryCodes verifies both currentPassword and a live 6-digit
// TOTP code before atomically replacing all recovery codes with 8 fresh
// one-time codes and writing a counts-only auth.mfa.recovery_codes_regenerated
// audit event.
func (s *UserMFAService) RegenerateRecoveryCodes(
	ctx context.Context,
	actor AuthenticatedUser,
	req model.UserMFATOTPRecoveryCodesRegenerateRequest,
) (model.UserMFATOTPRecoveryCodesRegenerateResponse, error) {
	if actor.ID == 0 {
		return model.UserMFATOTPRecoveryCodesRegenerateResponse{}, fmt.Errorf("%w: invalid actor identity", ErrValidationFailed)
	}
	if strings.TrimSpace(req.CurrentPassword) == "" {
		return model.UserMFATOTPRecoveryCodesRegenerateResponse{}, fmt.Errorf("%w: currentPassword is required", ErrValidationFailed)
	}
	if len(req.CurrentPassword) > maxUserPasswordBytes {
		return model.UserMFATOTPRecoveryCodesRegenerateResponse{}, fmt.Errorf("%w: currentPassword exceeds maximum length", ErrValidationFailed)
	}
	code, err := validateTOTPCodeFormat(req.Code)
	if err != nil {
		return model.UserMFATOTPRecoveryCodesRegenerateResponse{}, err
	}
	if s.keyring == nil {
		return model.UserMFATOTPRecoveryCodesRegenerateResponse{}, errors.New("credential vault keyring is not configured")
	}
	if s.users == nil {
		return model.UserMFATOTPRecoveryCodesRegenerateResponse{}, errors.New("user password reader is not configured")
	}

	existingUser, storedHash, err := s.users.FindManagedUserByID(ctx, actor.ID)
	if err != nil {
		return model.UserMFATOTPRecoveryCodesRegenerateResponse{}, err
	}
	if existingUser == nil || !existingUser.IsActive {
		return model.UserMFATOTPRecoveryCodesRegenerateResponse{}, ErrInvalidCredentials
	}
	pwVerified, err := s.auth.verifyPasswordBounded(ctx, req.CurrentPassword, storedHash)
	if err != nil {
		return model.UserMFATOTPRecoveryCodesRegenerateResponse{}, err
	}
	if !pwVerified {
		return model.UserMFATOTPRecoveryCodesRegenerateResponse{}, ErrInvalidCredentials
	}

	rec, err := s.store.GetByUserID(ctx, actor.ID)
	if err != nil {
		return model.UserMFATOTPRecoveryCodesRegenerateResponse{}, err
	}
	if rec == nil || !rec.Enabled {
		return model.UserMFATOTPRecoveryCodesRegenerateResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, ErrMFANotEnabled)
	}

	secret, err := s.keyring.Decrypt(mfaTOTPAAD(actor.ID), rec.SecretCiphertext)
	if err != nil {
		return model.UserMFATOTPRecoveryCodesRegenerateResponse{}, errors.New("failed to decrypt mfa secret")
	}
	now := s.now().UTC()
	matchedStep, ok, err := totp.VerifyCode(secret, code, now, rec.LastUsedStep)
	if err != nil {
		return model.UserMFATOTPRecoveryCodesRegenerateResponse{}, errors.New("failed to verify mfa code")
	}
	if !ok {
		return model.UserMFATOTPRecoveryCodesRegenerateResponse{}, ErrInvalidMFACode
	}

	recoveryCodes, recoveryHashes, err := s.generateAndHashRecoveryCodes(actor.ID)
	if err != nil {
		return model.UserMFATOTPRecoveryCodesRegenerateResponse{}, err
	}

	remaining, err := s.store.RegenerateRecoveryCodesWithAudit(ctx, actor.ID, matchedStep, recoveryHashes, now)
	if err != nil {
		if errors.Is(err, ErrMFANotEnabled) {
			return model.UserMFATOTPRecoveryCodesRegenerateResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		return model.UserMFATOTPRecoveryCodesRegenerateResponse{}, err
	}
	return model.UserMFATOTPRecoveryCodesRegenerateResponse{
		RecoveryCodes:          recoveryCodes,
		RecoveryCodesRemaining: remaining,
	}, nil
}

func (s *UserMFAService) generateAndHashRecoveryCodes(userID uint64) ([]string, []string, error) {
	recoveryKey, err := s.auth.recoveryCodeKey()
	if err != nil {
		return nil, nil, errors.New("mfa recovery key is not configured")
	}
	codes, err := totp.GenerateRecoveryCodes(totp.RecoveryCodeCount)
	if err != nil {
		return nil, nil, errors.New("failed to generate mfa recovery codes")
	}
	hashes := make([]string, len(codes))
	for i, c := range codes {
		h, err := totp.HashRecoveryCode(recoveryKey, userID, c)
		if err != nil {
			return nil, nil, errors.New("failed to hash mfa recovery codes")
		}
		hashes[i] = h
	}
	return codes, hashes, nil
}

// Disable verifies both currentPassword and a live 6-digit TOTP code before
// deleting the caller's TOTP row and recording an atomic auth.mfa.disabled audit.
func (s *UserMFAService) Disable(
	ctx context.Context,
	actor AuthenticatedUser,
	req model.UserMFATOTPDisableRequest,
) (model.UserMFATOTPStatusResponse, error) {
	if actor.ID == 0 {
		return model.UserMFATOTPStatusResponse{}, fmt.Errorf("%w: invalid actor identity", ErrValidationFailed)
	}
	// M8: Refuse disabling TOTP MFA while an active security policy mandates it
	// for this operator's role; advise regenerating recovery codes instead.
	effectivePolicy := actor.SecurityPolicy
	if s.policy != nil {
		livePolicy, err := s.policy.GetSecurityPolicy(ctx)
		if err != nil {
			return model.UserMFATOTPStatusResponse{}, err
		}
		effectivePolicy = livePolicy
	}
	if effectivePolicy.RequiresMFAForRole(actor.Role) {
		return model.UserMFATOTPStatusResponse{}, ErrMFARequiredByPolicy
	}
	if strings.TrimSpace(req.CurrentPassword) == "" {
		return model.UserMFATOTPStatusResponse{}, fmt.Errorf("%w: currentPassword is required", ErrValidationFailed)
	}
	if len(req.CurrentPassword) > maxUserPasswordBytes {
		return model.UserMFATOTPStatusResponse{}, fmt.Errorf("%w: currentPassword exceeds maximum length", ErrValidationFailed)
	}
	code, err := validateTOTPCodeFormat(req.Code)
	if err != nil {
		return model.UserMFATOTPStatusResponse{}, err
	}
	if s.keyring == nil {
		return model.UserMFATOTPStatusResponse{}, errors.New("credential vault keyring is not configured")
	}
	if s.users == nil {
		return model.UserMFATOTPStatusResponse{}, errors.New("user password reader is not configured")
	}

	existingUser, storedHash, err := s.users.FindManagedUserByID(ctx, actor.ID)
	if err != nil {
		return model.UserMFATOTPStatusResponse{}, err
	}
	if existingUser == nil || !existingUser.IsActive {
		return model.UserMFATOTPStatusResponse{}, ErrInvalidCredentials
	}
	pwVerified, err := s.auth.verifyPasswordBounded(ctx, req.CurrentPassword, storedHash)
	if err != nil {
		return model.UserMFATOTPStatusResponse{}, err
	}
	if !pwVerified {
		return model.UserMFATOTPStatusResponse{}, ErrInvalidCredentials
	}

	rec, err := s.store.GetByUserID(ctx, actor.ID)
	if err != nil {
		return model.UserMFATOTPStatusResponse{}, err
	}
	if rec == nil || !rec.Enabled {
		return model.UserMFATOTPStatusResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, ErrMFANotEnabled)
	}

	secret, err := s.keyring.Decrypt(mfaTOTPAAD(actor.ID), rec.SecretCiphertext)
	if err != nil {
		return model.UserMFATOTPStatusResponse{}, errors.New("failed to decrypt mfa secret")
	}
	_, ok, err := totp.VerifyCode(secret, code, s.now().UTC(), rec.LastUsedStep)
	if err != nil {
		return model.UserMFATOTPStatusResponse{}, errors.New("failed to verify mfa code")
	}
	if !ok {
		return model.UserMFATOTPStatusResponse{}, ErrInvalidMFACode
	}

	if err := s.store.DisableWithAudit(ctx, actor.ID); err != nil {
		if errors.Is(err, ErrMFANotEnabled) {
			return model.UserMFATOTPStatusResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		return model.UserMFATOTPStatusResponse{}, err
	}
	return model.UserMFATOTPStatusResponse{
		Enabled:                false,
		EnrolledAt:             nil,
		VerifiedAt:             nil,
		RecoveryCodesRemaining: 0,
	}, nil
}

// AdminResetMFA removes targetUserID's TOTP enrollment, bumps their
// authorization_version to revoke all existing sessions, and records an atomic
// user.mfa_reset audit event. Administrators cannot reset their own MFA via
// this route (must use POST /me/mfa/totp/disable).
func (s *UserMFAService) AdminResetMFA(
	ctx context.Context,
	adminActor AuthenticatedUser,
	targetUserID uint64,
) (model.SessionMutationResponse, error) {
	if !isAdmin(adminActor) || adminActor.ID == 0 {
		return model.SessionMutationResponse{}, ErrQueryCredentialForbidden
	}
	if targetUserID == 0 {
		return model.SessionMutationResponse{}, fmt.Errorf("%w: user id must be positive", ErrValidationFailed)
	}
	if adminActor.ID == targetUserID {
		return model.SessionMutationResponse{}, fmt.Errorf("%w: use POST /me/mfa/totp/disable to disable your own two-factor authentication", ErrSelfActionForbidden)
	}
	if err := s.store.AdminResetMFAWithAudit(ctx, adminActor.ID, targetUserID); err != nil {
		return model.SessionMutationResponse{}, err
	}
	return model.SessionMutationResponse{
		Status:          "mfa_reset",
		SessionsRevoked: true,
	}, nil
}

// IsUserMFAEnabled reports whether userID currently has an active TOTP enrollment.
func (s *UserMFAService) IsUserMFAEnabled(ctx context.Context, userID uint64) (bool, error) {
	if s == nil || s.store == nil || userID == 0 {
		return false, nil
	}
	rec, err := s.store.GetByUserID(ctx, userID)
	if err != nil {
		return false, err
	}
	return rec != nil && rec.Enabled, nil
}

// VerifyStepUpTOTP verifies a single-use RFC 6238 TOTP code for governed
// high-risk operations (such as database remediation), atomically advances
// last_used_step under FOR UPDATE so the matched 30s step can never be replayed,
// and returns a non-secret step_up_proof_ref ("totp:<step>:<16-hex-nonce>").
func (s *UserMFAService) VerifyStepUpTOTP(ctx context.Context, userID uint64, code string) (string, error) {
	if userID == 0 {
		return "", ErrDBRemediationStepUpRequired
	}
	if s == nil || s.store == nil || s.keyring == nil {
		return "", errors.New("step-up mfa verifier is not configured")
	}

	rec, err := s.store.GetByUserID(ctx, userID)
	if err != nil {
		return "", err
	}
	if rec == nil || !rec.Enabled {
		return "", ErrDBRemediationStepUpRequired
	}

	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		return "", ErrDBRemediationStepUpRequired
	}
	validatedCode, err := validateTOTPCodeFormat(trimmed)
	if err != nil {
		return "", ErrInvalidMFACode
	}

	secret, err := s.keyring.Decrypt(mfaTOTPAAD(userID), rec.SecretCiphertext)
	if err != nil {
		return "", errors.New("failed to decrypt mfa secret")
	}
	matchedStep, ok, err := totp.VerifyCode(secret, validatedCode, s.now().UTC(), rec.LastUsedStep)
	if err != nil {
		return "", errors.New("failed to verify mfa code")
	}
	if !ok {
		return "", ErrInvalidMFACode
	}

	consumed, err := s.store.ConsumeStepUpStep(ctx, userID, matchedStep)
	if err != nil {
		if errors.Is(err, ErrMFANotEnabled) {
			return "", ErrDBRemediationStepUpRequired
		}
		return "", err
	}
	if !consumed {
		return "", ErrInvalidMFACode
	}

	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", errors.New("failed to generate step-up proof reference")
	}
	return fmt.Sprintf("totp:%d:%s", matchedStep, hex.EncodeToString(raw[:])), nil
}

func (s *UserMFAService) now() time.Time {
	if s != nil && s.clock != nil {
		return s.clock.Now()
	}
	return time.Now()
}

func validateTOTPCodeFormat(raw string) (string, error) {
	code := strings.TrimSpace(raw)
	if len(code) != totp.Digits {
		return "", fmt.Errorf("%w: code must be a 6-digit numeric string", ErrValidationFailed)
	}
	for i := 0; i < len(code); i++ {
		if code[i] < '0' || code[i] > '9' {
			return "", fmt.Errorf("%w: code must be a 6-digit numeric string", ErrValidationFailed)
		}
	}
	return code, nil
}
