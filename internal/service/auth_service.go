// Package service provides authentication business logic — credential validation and token generation.
package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/totp"
)

var (
	ErrInvalidCredentials = errors.New("invalid credentials")
	// ErrMFARequired is returned when password authentication succeeded for an
	// account with TOTP MFA enabled, but no totpCode was provided.
	ErrMFARequired = errors.New("two-factor authentication code is required")
	// ErrInvalidMFACode is returned when a submitted TOTP code is invalid or replayed.
	ErrInvalidMFACode = errors.New("invalid two-factor authentication code")
)

// MFARejectedError wraps ErrInvalidMFACode while carrying the verified user ID
// so the login handler can emit an attributed auth.mfa.rejected audit event
// without leaking account details to the client.
type MFARejectedError struct {
	UserID uint64
}

func (e *MFARejectedError) Error() string { return ErrInvalidMFACode.Error() }
func (e *MFARejectedError) Unwrap() error { return ErrInvalidMFACode }

// AuthMFATOTPStore is the narrow consumer-owned persistence interface used by
// AuthService during login to check TOTP enrollment, atomically advance the
// replay-prevention time step, and atomically consume one-time recovery codes.
type AuthMFATOTPStore interface {
	GetByUserID(ctx context.Context, userID uint64) (*model.UserMFATOTPRecord, error)
	AdvanceLoginStep(ctx context.Context, userID uint64, matchedStep int64) (bool, error)
	ConsumeRecoveryCode(ctx context.Context, userID uint64, codeHash string, now time.Time) (bool, error)
}

// ErrLoginConcurrencyLimited is returned when all bounded Argon2id verification
// slots are occupied past the wait budget, protecting the process from OOM
// spikes under concurrent login bursts (each Argon2id verify uses ~64 MiB).
var ErrLoginConcurrencyLimited = errors.New("login verification concurrency limit reached")

// ErrInvalidAuthorizationMutation is returned when an internal authorization-state
// mutator receives unusable arguments (zero user id, empty role/password). It is
// distinct from ErrInvalidToken so callers never confuse argument checks with
// Backend Bearer Credential verification failures.
var ErrInvalidAuthorizationMutation = errors.New("invalid authorization mutation")

// UserCredentialRepository loads and mutates durable user authorization state.
// FindByID is required on every protected request so current active role and
// Authorization Version are authoritative. Mutators bump Authorization Version
// before returning success so prior Backend Bearer Credentials fail immediately.
type UserCredentialRepository interface {
	FindByEmail(email string) (*model.UserCredential, error)
	FindByID(id uint64) (*model.UserCredential, error)
	// ChangeRole sets the user's role by name and bumps Authorization Version.
	ChangeRole(userID uint64, roleName string) error
	// SetActive sets whether the user may authenticate and bumps Authorization Version.
	SetActive(userID uint64, active bool) error
	// UpdatePasswordHash replaces the password hash and bumps Authorization Version.
	// Use for password resets where prior tokens must be invalidated.
	UpdatePasswordHash(userID uint64, passwordHash string) error
	// UpgradePasswordHash atomically replaces the password hash without
	// bumping Authorization Version, but only if the current hash matches
	// expectedOldHash (compare-and-swap). This prevents a stale login from
	// overwriting a password reset or concurrent change. Returns nil on
	// success; returns an error (including when zero rows match) on failure.
	UpgradePasswordHash(userID uint64, expectedOldHash, newPasswordHash string) error
	// CountLegacyHashUsers returns the number of users whose stored password
	// hash is not Argon2id. The count carries no identity-bearing information.
	CountLegacyHashUsers() (int64, error)
}

const defaultArgonWaitTimeout = 250 * time.Millisecond

type AuthService struct {
	repo        UserCredentialRepository
	signingKey  []byte
	nowProvider func() time.Time
	argonSem    chan struct{}
	argonWait   time.Duration
	mfaStore    AuthMFATOTPStore
	mfaKeyring  *credvault.Keyring
}

func defaultArgonConcurrency() int {
	n := runtime.NumCPU() / 2
	if n < 2 {
		n = 2
	}
	return n
}

func NewAuthService(repo UserCredentialRepository, signingSecret string) *AuthService {
	return &AuthService{
		repo:        repo,
		signingKey:  []byte(signingSecret),
		nowProvider: time.Now,
		argonSem:    make(chan struct{}, defaultArgonConcurrency()),
		argonWait:   defaultArgonWaitTimeout,
	}
}

// WithArgonConcurrency overrides the bounded Argon2id concurrency semaphore and
// wait timeout. Used by tests and deployments with custom memory ceilings.
func (s *AuthService) WithArgonConcurrency(maxConcurrent int, wait time.Duration) *AuthService {
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}
	if wait <= 0 {
		wait = defaultArgonWaitTimeout
	}
	s.argonSem = make(chan struct{}, maxConcurrent)
	s.argonWait = wait
	return s
}

// AcquireArgonSlot reserves one bounded Argon2id worker slot or returns
// ErrLoginConcurrencyLimited when all slots remain busy past the wait budget.
// Used by AuthService and UserAdminService to share one OOM-safe memory cap.
func (s *AuthService) acquireArgonSlot(ctx context.Context) (func(), error) {
	if s.argonSem == nil {
		return func() {}, nil
	}
	select {
	case s.argonSem <- struct{}{}:
		return func() { <-s.argonSem }, nil
	default:
	}
	timer := time.NewTimer(s.argonWait)
	defer timer.Stop()
	select {
	case s.argonSem <- struct{}{}:
		return func() { <-s.argonSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, ErrLoginConcurrencyLimited
	}
}

// hashPasswordBounded hashes password using Argon2id within the AuthService's
// bounded concurrency semaphore.
func (s *AuthService) hashPasswordBounded(ctx context.Context, password string) (string, error) {
	if s == nil {
		return HashPasswordArgon2id(password), nil
	}
	release, err := s.acquireArgonSlot(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	return HashPasswordArgon2id(password), nil
}

// verifyPasswordBounded verifies password against storedHash within the
// AuthService's bounded concurrency semaphore (legacy SHA-256 bypasses the slot).
func (s *AuthService) verifyPasswordBounded(ctx context.Context, password, storedHash string) (bool, error) {
	if IsLegacyHash(storedHash) || s == nil {
		return VerifyPassword(password, storedHash), nil
	}
	release, err := s.acquireArgonSlot(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	return VerifyPassword(password, storedHash), nil
}

// WithClock replaces the issuance clock. Used by tests to pin IssuedAt; production
// keeps time.Now. Returns the receiver for fluent wiring.
func (s *AuthService) WithClock(clock func() time.Time) *AuthService {
	if clock != nil {
		s.nowProvider = clock
	}
	return s
}

// WithMFATOTP enables optional RFC 6238 TOTP enforcement on local password
// logins for accounts that have verified TOTP enrollment.
func (s *AuthService) WithMFATOTP(store AuthMFATOTPStore, keyring *credvault.Keyring) *AuthService {
	s.mfaStore = store
	s.mfaKeyring = keyring
	return s
}

func (s *AuthService) Login(email string, password string) (*model.LoginResponse, error) {
	return s.LoginContext(context.Background(), email, password)
}

func (s *AuthService) LoginContext(ctx context.Context, email string, password string) (*model.LoginResponse, error) {
	return s.LoginWithMFAContext(ctx, email, password, "")
}

// LoginWithMFAContext verifies email, active status, password, and (when
// enabled on the account) RFC 6238 TOTP code with atomic replay protection.
func (s *AuthService) LoginWithMFAContext(ctx context.Context, email, password, totpCode string) (*model.LoginResponse, error) {
	resp, _, err := s.LoginWithMFARecoveryContext(ctx, email, password, totpCode, "")
	return resp, err
}

// LoginWithMFARecoveryContext verifies email, active status, password, and
// (when enabled on the account) either an RFC 6238 TOTP code OR a one-time
// recovery code. Providing both totpCode and recoveryCode fails with
// ErrValidationFailed. Returns (response, usedRecoveryCode, error).
func (s *AuthService) LoginWithMFARecoveryContext(ctx context.Context, email, password, totpCode, recoveryCode string) (*model.LoginResponse, bool, error) {
	trimmedTOTP := strings.TrimSpace(totpCode)
	trimmedRecovery := strings.TrimSpace(recoveryCode)
	if trimmedTOTP != "" && trimmedRecovery != "" {
		return nil, false, fmt.Errorf("%w: totpCode and recoveryCode are mutually exclusive", ErrValidationFailed)
	}

	normalizedEmail := strings.TrimSpace(strings.ToLower(email))
	var (
		user *model.UserCredential
		err  error
	)
	if ctxRepo, ok := s.repo.(interface {
		FindByEmailContext(context.Context, string) (*model.UserCredential, error)
	}); ok {
		user, err = ctxRepo.FindByEmailContext(ctx, normalizedEmail)
	} else {
		user, err = s.repo.FindByEmail(normalizedEmail)
	}
	if err != nil {
		return nil, false, err
	}
	// Disabled and missing users share the same generic failure as a bad password
	// so login never discloses account state.
	if user == nil || !user.IsActive {
		return nil, false, ErrInvalidCredentials
	}

	var verified bool
	if IsLegacyHash(user.PasswordHash) {
		verified = VerifyPassword(password, user.PasswordHash)
	} else {
		release, slotErr := s.acquireArgonSlot(ctx)
		if slotErr != nil {
			return nil, false, slotErr
		}
		verified = VerifyPassword(password, user.PasswordHash)
		release()
	}
	if !verified {
		return nil, false, ErrInvalidCredentials
	}

	// Enforce optional TOTP MFA only after password authentication succeeds so
	// unauthenticated callers cannot probe whether an account has MFA enabled.
	usedRecoveryCode := false
	if s.mfaStore != nil {
		rec, mfaErr := s.mfaStore.GetByUserID(ctx, user.ID)
		if mfaErr != nil {
			return nil, false, mfaErr
		}
		if rec != nil && rec.Enabled {
			if trimmedTOTP == "" && trimmedRecovery == "" {
				return nil, false, ErrMFARequired
			}
			if trimmedRecovery != "" {
				recoveryKey, keyErr := s.recoveryCodeKey()
				if keyErr != nil {
					return nil, false, errors.New("mfa recovery key is not configured")
				}
				codeHash, hashErr := totp.HashRecoveryCode(recoveryKey, user.ID, trimmedRecovery)
				if hashErr != nil {
					if errors.Is(hashErr, totp.ErrInvalidRecoveryCode) {
						return nil, false, &MFARejectedError{UserID: user.ID}
					}
					return nil, false, errors.New("failed to verify mfa recovery code")
				}
				consumed, consumeErr := s.mfaStore.ConsumeRecoveryCode(ctx, user.ID, codeHash, s.nowProvider().UTC())
				if consumeErr != nil {
					return nil, false, consumeErr
				}
				if !consumed {
					return nil, false, &MFARejectedError{UserID: user.ID}
				}
				usedRecoveryCode = true
			} else {
				if s.mfaKeyring == nil {
					return nil, false, errors.New("mfa keyring is not configured")
				}
				secret, decErr := s.mfaKeyring.Decrypt(mfaTOTPAAD(user.ID), rec.SecretCiphertext)
				if decErr != nil {
					return nil, false, errors.New("failed to decrypt mfa secret")
				}
				step, ok, verErr := totp.VerifyCode(secret, trimmedTOTP, s.nowProvider().UTC(), rec.LastUsedStep)
				if verErr != nil {
					return nil, false, errors.New("failed to verify mfa code")
				}
				if !ok {
					return nil, false, &MFARejectedError{UserID: user.ID}
				}
				advanced, advErr := s.mfaStore.AdvanceLoginStep(ctx, user.ID, step)
				if advErr != nil {
					return nil, false, advErr
				}
				if !advanced {
					return nil, false, &MFARejectedError{UserID: user.ID}
				}
			}
		}
	}

	// Transparent legacy migration: successful login with a legacy SHA-256 hash
	// atomically upgrades the stored representation to Argon2id. The upgrade
	// uses UpgradePasswordHash which does not bump Authorization Version —
	// the user just authenticated and no prior tokens need invalidation.
	// If the upgrade write fails, login fails atomically: no token is issued and
	// the existing hash is never replaced. This ensures the migration contract
	// is all-or-nothing.
	if IsLegacyHash(user.PasswordHash) {
		release, slotErr := s.acquireArgonSlot(ctx)
		if slotErr != nil {
			return nil, false, slotErr
		}
		newHash := HashPasswordArgon2id(password)
		release()
		oldHash := user.PasswordHash
		var upgradeErr error
		if ctxRepo, ok := s.repo.(interface {
			UpgradePasswordHashContext(context.Context, uint64, string, string) error
		}); ok {
			upgradeErr = ctxRepo.UpgradePasswordHashContext(ctx, user.ID, oldHash, newHash)
		} else {
			upgradeErr = s.repo.UpgradePasswordHash(user.ID, oldHash, newHash)
		}
		if upgradeErr != nil {
			// CAS failure means the hash changed between our read and write
			// (password reset, concurrent login, etc.). The login itself was
			// valid but the migration atomicity contract requires all-or-nothing.
			return nil, false, ErrInvalidCredentials
		}
		user.PasswordHash = newHash
	}

	return &model.LoginResponse{
		Token:       s.issueToken(user),
		Role:        user.RoleName,
		UserID:      user.ID,
		Email:       user.Email,
		DisplayName: user.DisplayName,
		AvatarKey:   user.AvatarKey,
	}, usedRecoveryCode, nil
}

func (s *AuthService) recoveryCodeKey() ([]byte, error) {
	if s == nil || len(s.signingKey) == 0 {
		return nil, totp.ErrInvalidRecoveryKey
	}
	return totp.DeriveRecoveryCodeKey(s.signingKey)
}

// LoginOIDCEmailContext issues a standard versioned Backend Bearer Credential
// for an email already verified by an upstream OIDC identity provider.
// Only pre-provisioned, active accounts are admitted; missing or disabled
// accounts fail closed with ErrInvalidCredentials without auto-provisioning.
func (s *AuthService) LoginOIDCEmailContext(ctx context.Context, verifiedEmail string) (*model.LoginResponse, string, error) {
	normalizedEmail := strings.TrimSpace(strings.ToLower(verifiedEmail))
	if normalizedEmail == "" {
		return nil, "", ErrInvalidCredentials
	}
	var (
		user *model.UserCredential
		err  error
	)
	if ctxRepo, ok := s.repo.(interface {
		FindByEmailContext(context.Context, string) (*model.UserCredential, error)
	}); ok {
		user, err = ctxRepo.FindByEmailContext(ctx, normalizedEmail)
	} else {
		user, err = s.repo.FindByEmail(normalizedEmail)
	}
	if err != nil {
		return nil, "", err
	}
	if user == nil || !user.IsActive {
		return nil, "", ErrInvalidCredentials
	}
	return &model.LoginResponse{
		Token:       s.issueToken(user),
		Role:        user.RoleName,
		UserID:      user.ID,
		Email:       user.Email,
		DisplayName: user.DisplayName,
		AvatarKey:   user.AvatarKey,
	}, user.Email, nil
}

// SyncOIDCRoleByEmailContext synchronizes a pre-provisioned active user's role
// to desiredRole when optional OIDC group-to-role mapping matches. It never
// auto-provisions unknown accounts and never demotes the last active admin.
func (s *AuthService) SyncOIDCRoleByEmailContext(ctx context.Context, verifiedEmail, desiredRole string) (bool, string, uint64, error) {
	normalizedEmail := strings.TrimSpace(strings.ToLower(verifiedEmail))
	if normalizedEmail == "" {
		return false, "", 0, ErrInvalidCredentials
	}
	roleName, err := validateManagedRole(desiredRole)
	if err != nil {
		return false, "", 0, err
	}
	if syncRepo, ok := s.repo.(interface {
		SyncOIDCUserRoleWithAudit(context.Context, string, string) (bool, string, uint64, error)
	}); ok {
		return syncRepo.SyncOIDCUserRoleWithAudit(ctx, normalizedEmail, roleName)
	}
	user, err := s.repo.FindByEmail(normalizedEmail)
	if err != nil {
		return false, "", 0, err
	}
	if user == nil || !user.IsActive {
		return false, "", 0, ErrInvalidCredentials
	}
	if user.RoleName == roleName {
		return false, user.RoleName, user.ID, nil
	}
	if err := s.repo.ChangeRole(user.ID, roleName); err != nil {
		return false, user.RoleName, user.ID, err
	}
	return true, roleName, user.ID, nil
}

// issueToken builds a Backend Bearer Credential claim:
// user id, Authorization Version, and issuance time. Role is intentionally
// omitted — current role is loaded from server-owned state on every verify.
func (s *AuthService) issueToken(user *model.UserCredential) string {
	payload := fmt.Sprintf("%d:%d:%d", user.ID, user.AuthorizationVersion, s.nowProvider().Unix())
	mac := hmac.New(sha256.New, s.signingKey)
	mac.Write([]byte(payload))
	signature := hex.EncodeToString(mac.Sum(nil))
	return base64.RawURLEncoding.EncodeToString([]byte(payload + ":" + signature))
}

// AuthenticatedUser is the verified identity for a protected request.
// Role is the current server-owned role at verification time, never a
// token-embedded role. IssuedAt is the credential's embedded issuance time;
// callers (query freshness middleware) enforce the fixed eight-hour max age.
type AuthenticatedUser struct {
	ID             uint64
	Role           string
	Email          string
	IssuedAt       time.Time
	AccessMode     string
	MFAEnrolled    bool
	SecurityPolicy model.SecurityPolicy
	AccessScope    model.AccessScope
}

// RequiresMFAEnrollment reports whether the workspace security policy requires
// this authenticated user to enroll in TOTP MFA before accessing general routes.
func (u AuthenticatedUser) RequiresMFAEnrollment() bool {
	return u.SecurityPolicy.RequiresMFAForRole(u.Role) && !u.MFAEnrolled
}

// ErrInvalidToken is returned when a token cannot be accepted (malformed,
// bad signature, inactive user, Authorization Version mismatch, or missing
// user). It carries no detail so callers never leak verification internals.
var ErrInvalidToken = errors.New("invalid token")

// VerifyToken decodes and verifies a Backend Bearer Credential. Acceptance
// requires a valid signature, positive user id, a matching current
// Authorization Version, and an active user. The returned Role is loaded from
// current server-owned state — a role that may once have been embedded in a
// signed token is never authoritative. Token age is NOT evaluated here; the
// fixed eight-hour query freshness bound remains enforced solely by the query
// execution middleware.
func (s *AuthService) VerifyToken(token string) (*AuthenticatedUser, error) {
	return s.VerifyTokenContext(context.Background(), token)
}

func (s *AuthService) VerifyTokenContext(ctx context.Context, token string) (*AuthenticatedUser, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil, ErrInvalidToken
	}
	decoded := string(raw)

	// Encoded form is "<payload>:<signature>" where payload is
	// "<id>:<authorizationVersion>:<issuedAtUnix>".
	lastColon := strings.LastIndex(decoded, ":")
	if lastColon <= 0 {
		return nil, ErrInvalidToken
	}
	payload := decoded[:lastColon]
	signature := decoded[lastColon+1:]

	mac := hmac.New(sha256.New, s.signingKey)
	mac.Write([]byte(payload))
	expected := hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(signature), []byte(expected)) {
		return nil, ErrInvalidToken
	}

	parts := strings.Split(payload, ":")
	if len(parts) != 3 {
		return nil, ErrInvalidToken
	}
	id, err := strconv.ParseUint(parts[0], 10, 64)
	if err != nil || id == 0 {
		return nil, ErrInvalidToken
	}
	tokenVersion, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil {
		return nil, ErrInvalidToken
	}
	issuedAtUnix, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return nil, ErrInvalidToken
	}

	if s.repo == nil {
		return nil, ErrInvalidToken
	}
	var current *model.UserCredential
	if ctxRepo, ok := s.repo.(interface {
		FindByIDContext(context.Context, uint64) (*model.UserCredential, error)
	}); ok {
		current, err = ctxRepo.FindByIDContext(ctx, id)
	} else {
		current, err = s.repo.FindByID(id)
	}
	if err != nil {
		return nil, err
	}
	// Missing, disabled, or Authorization Version mismatch all collapse to the
	// same invalid-token outcome — never disclose which check failed.
	if current == nil || !current.IsActive || current.AuthorizationVersion != tokenVersion {
		return nil, ErrInvalidToken
	}

	accessMode := current.AccessMode
	if accessMode == "" {
		accessMode = model.AccessModeGlobal
	}
	scope := current.AccessScope
	if current.RoleName == "admin" || accessMode != model.AccessModeScoped {
		scope = model.UnrestrictedAccessScope()
	}

	return &AuthenticatedUser{
		ID:             id,
		Role:           current.RoleName,
		Email:          current.Email,
		IssuedAt:       time.Unix(issuedAtUnix, 0),
		AccessMode:     accessMode,
		MFAEnrolled:    current.MFAEnrolled,
		SecurityPolicy: current.SecurityPolicy,
		AccessScope:    scope,
	}, nil
}

// ChangeUserRole updates the user's role and invalidates every previously
// issued Backend Bearer Credential via Authorization Version bump. No HTTP
// surface is exposed here; this is the internal seam role-admin paths call.
func (s *AuthService) ChangeUserRole(userID uint64, roleName string) error {
	roleName = strings.TrimSpace(roleName)
	if userID == 0 || roleName == "" {
		return ErrInvalidAuthorizationMutation
	}
	return s.repo.ChangeRole(userID, roleName)
}

// SetUserActive enables or disables the user and invalidates prior credentials.
// Disablement must take effect on the next protected request.
func (s *AuthService) SetUserActive(userID uint64, active bool) error {
	if userID == 0 {
		return ErrInvalidAuthorizationMutation
	}
	return s.repo.SetActive(userID, active)
}

// ResetUserPassword replaces the password hash with Argon2id and invalidates
// prior credentials so a reset cannot leave outstanding Backend Bearer
// Credentials usable.
func (s *AuthService) ResetUserPassword(userID uint64, newPassword string) error {
	if userID == 0 || newPassword == "" {
		return ErrInvalidAuthorizationMutation
	}
	return s.repo.UpdatePasswordHash(userID, HashPasswordArgon2id(newPassword))
}

// LegacyHashCount returns the number of users whose stored password hash is
// not yet Argon2id. The count carries no identity-bearing information.
func (s *AuthService) LegacyHashCount() (int64, error) {
	return s.repo.CountLegacyHashUsers()
}
