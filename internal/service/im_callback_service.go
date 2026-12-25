package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
)

var (
	// ErrIMCallbackConfigNotFound indicates the IM callback config does not exist.
	ErrIMCallbackConfigNotFound = errors.New("im callback configuration not found")
	// ErrIMCallbackUnauthorized collapses missing/inactive/bad-signature/bad-tenant failures to uniform 401.
	ErrIMCallbackUnauthorized = errors.New("invalid IM callback signature or credentials")
	// ErrIMCallbackRateLimited indicates the inbound IM callback rate limit was exceeded.
	ErrIMCallbackRateLimited = errors.New("IM callback rate limit exceeded")
	// ErrIMCallbackReplayed indicates a duplicate callback nonce within the replay window.
	ErrIMCallbackReplayed = errors.New("IM callback has already been processed")
	// ErrIMIdentityNotFound indicates the user IM identity binding does not exist.
	ErrIMIdentityNotFound = errors.New("user IM identity binding not found")
	// ErrIMIdentityConflict indicates a duplicate (provider, tenant, externalUser) or (user, provider, tenant) binding.
	ErrIMIdentityConflict = errors.New("user IM identity binding already exists")
	// ErrIMIdentityNotBound indicates the external IM user is not bound to any ControlHub operator.
	ErrIMIdentityNotBound = errors.New("external IM user is not bound to a ControlHub operator")
	// ErrIMActorForbidden indicates the bound ControlHub user is inactive or lacks required permissions.
	ErrIMActorForbidden = errors.New("bound ControlHub operator is not permitted to perform IM approvals")
	// ErrIMCallbackProductionForbidden indicates the requested approval/action violates the ADR-7 non-production boundary.
	ErrIMCallbackProductionForbidden = errors.New("IM interactive callbacks are restricted to non-production low/medium risk approvals only")
	// ErrIMCallbackVersionConflict indicates an optimistic concurrency conflict on config update.
	ErrIMCallbackVersionConflict = errors.New("im callback configuration version conflict")
)

var fixedDummyIMDigest = sha256.Sum256([]byte("controlhub-im-callback-dummy-secret"))

// IMCallbackRewrapRow carries encrypted secret fields for one im_callback_configs row during vault rewrap.
type IMCallbackRewrapRow struct {
	ID                          uint64
	CallbackKey                 string
	SigningSecretCiphertext     string
	SigningSecretKeyID          string
	VerificationTokenCiphertext string
	VerificationTokenKeyID      string
}

// IMCallbackRepository persists IM callback configs, user bindings, and replay nonces.
type IMCallbackRepository interface {
	ListIMCallbackConfigs(ctx context.Context) ([]model.IMCallbackConfig, error)
	GetIMCallbackConfigByID(ctx context.Context, id uint64) (*model.IMCallbackConfigRecord, error)
	GetIMCallbackConfigByKey(ctx context.Context, callbackKey string) (*model.IMCallbackConfigRecord, error)
	CreateIMCallbackConfigWithAudit(ctx context.Context, actorUserID uint64, rec model.IMCallbackConfigRecord, now time.Time) (model.IMCallbackConfig, error)
	UpdateIMCallbackConfigWithAudit(ctx context.Context, actorUserID uint64, rec model.IMCallbackConfigRecord, expectedVersion *uint64, now time.Time) (model.IMCallbackConfig, error)
	DeleteIMCallbackConfigWithAudit(ctx context.Context, actorUserID, id uint64) error
	RewrapIMCallbackSecretsWithAudit(
		ctx context.Context,
		primaryKeyID string,
		actorUserID uint64,
		rewrapFn func(row IMCallbackRewrapRow) (sigCT, sigKeyID, verCT, verKeyID string, changed bool, err error),
	) (model.QueryCredentialSecretRewrapResult, error)
	ListUserIMIdentities(ctx context.Context, userID *uint64, provider string) ([]model.UserIMIdentity, error)
	CreateUserIMIdentityWithAudit(ctx context.Context, actorUserID uint64, req model.UserIMIdentityCreateRequest, now time.Time) (model.UserIMIdentity, error)
	DeleteUserIMIdentityWithAudit(ctx context.Context, actorUserID, id uint64) error
	FindUserIMIdentityByExternal(ctx context.Context, provider, tenantID, externalUserID string) (*model.UserIMIdentity, error)
	RecordIMCallbackNonce(ctx context.Context, configID uint64, nonceSHA256 [32]byte, expiresAt, now time.Time) (bool, error)
	TouchIMCallbackLastReceived(ctx context.Context, configID uint64, now time.Time) error
}

// IMApprovalAuditContext records zero-trust channel attribution in audit_events.
type IMApprovalAuditContext struct {
	Provider           string
	CallbackConfigID   uint64
	ExternalUserIDHash string
	StepOrder          int
}

// IMApprovalRepository performs transactional non-production approval/rejection
// strictly re-verifying DB tier, risk, scope, status, and two-person separation.
type IMApprovalRepository interface {
	ProcessIMChangeDecision(ctx context.Context, actor AuthenticatedUser, changeID, expectedVersion uint64, action, reason string, auditCtx IMApprovalAuditContext, now time.Time) (string, error)
	ProcessIMRunbookExecutionDecision(ctx context.Context, actor AuthenticatedUser, execID uint64, action, reason string, auditCtx IMApprovalAuditContext, now time.Time) (string, error)
	ProcessIMQueryAccessDecision(ctx context.Context, actor AuthenticatedUser, reqID, expectedVersion uint64, action, reason string, auditCtx IMApprovalAuditContext, now time.Time) (string, error)
	ProcessIMDataExportDecision(ctx context.Context, actor AuthenticatedUser, ticketID, expectedVersion uint64, action, reason string, auditCtx IMApprovalAuditContext, now time.Time) (string, error)
}

// IMLiveUserReader resolves live operator state (is_active, role, MFA, AccessScope).
type IMLiveUserReader interface {
	FindByIDContext(ctx context.Context, id uint64) (*model.UserCredential, error)
}

// IMCallbackService manages admin IM callback configs, user bindings, Vault
// key rewrapping, and hardened public interactive approval callback processing.
type IMCallbackService struct {
	repo        IMCallbackRepository
	approvals   IMApprovalRepository
	users       IMLiveUserReader
	rateLimiter AlertIngestRateLimitStore
	keyring     *credvault.Keyring
	clock       Clock
	onCallback  func(provider, result string)
}

// WithMetricsObserver attaches a low-cardinality metric hook for inbound IM callback outcomes.
func (s *IMCallbackService) WithMetricsObserver(fn func(provider, result string)) *IMCallbackService {
	if s != nil {
		s.onCallback = fn
	}
	return s
}

// NewIMCallbackService constructs an IMCallbackService.
func NewIMCallbackService(
	repo IMCallbackRepository,
	approvals IMApprovalRepository,
	users IMLiveUserReader,
	rateLimiter AlertIngestRateLimitStore,
	keyring *credvault.Keyring,
	clock Clock,
) *IMCallbackService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &IMCallbackService{
		repo:        repo,
		approvals:   approvals,
		users:       users,
		rateLimiter: rateLimiter,
		keyring:     keyring,
		clock:       clock,
	}
}

// IMCallbackSigningSecretAAD returns the domain-separated Vault GCM AAD for signing secrets.
func IMCallbackSigningSecretAAD(callbackKey string) string {
	return "im-callback-signing:" + callbackKey
}

// IMCallbackVerificationTokenAAD returns the domain-separated Vault GCM AAD for optional verification/AES keys.
func IMCallbackVerificationTokenAAD(callbackKey string) string {
	return "im-callback-verification:" + callbackKey
}

func (s *IMCallbackService) ListConfigs(ctx context.Context, actor AuthenticatedUser) ([]model.IMCallbackConfig, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return nil, ErrQueryCredentialForbidden
	}
	items, err := s.repo.ListIMCallbackConfigs(ctx)
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []model.IMCallbackConfig{}, nil
	}
	return items, nil
}

func (s *IMCallbackService) GetConfig(ctx context.Context, actor AuthenticatedUser, id uint64) (model.IMCallbackConfig, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.IMCallbackConfig{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.IMCallbackConfig{}, fmt.Errorf("%w: im callback id must be positive", ErrValidationFailed)
	}
	rec, err := s.repo.GetIMCallbackConfigByID(ctx, id)
	if err != nil {
		return model.IMCallbackConfig{}, err
	}
	return rec.IMCallbackConfig, nil
}

func (s *IMCallbackService) CreateConfig(ctx context.Context, actor AuthenticatedUser, req model.IMCallbackConfigCreateRequest) (model.IMCallbackConfig, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.IMCallbackConfig{}, ErrQueryCredentialForbidden
	}
	if s.keyring == nil {
		return model.IMCallbackConfig{}, errors.New("credential encryption keyring is required")
	}
	name, err := model.ValidateIMCallbackName(req.Name)
	if err != nil {
		return model.IMCallbackConfig{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	provider, err := model.ValidateIMProvider(req.Provider)
	if err != nil {
		return model.IMCallbackConfig{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	tenant, err := model.ValidateIMTenantID(req.ExpectedTenantID)
	if err != nil {
		return model.IMCallbackConfig{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	signingSecret, err := model.ValidateIMSecret("signingSecret", req.SigningSecret, true)
	if err != nil {
		return model.IMCallbackConfig{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	var verToken string
	if req.VerificationToken != nil {
		verToken, err = model.ValidateIMSecret("verificationToken", *req.VerificationToken, false)
		if err != nil {
			return model.IMCallbackConfig{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
	}
	key, err := generateRandomKey43()
	if err != nil {
		return model.IMCallbackConfig{}, err
	}
	sigCT, sigKeyID, err := s.keyring.Encrypt(IMCallbackSigningSecretAAD(key), signingSecret)
	if err != nil {
		return model.IMCallbackConfig{}, fmt.Errorf("encrypt IM signing secret: %w", err)
	}
	var verCT, verKeyID string
	if verToken != "" {
		verCT, verKeyID, err = s.keyring.Encrypt(IMCallbackVerificationTokenAAD(key), verToken)
		if err != nil {
			return model.IMCallbackConfig{}, fmt.Errorf("encrypt IM verification token: %w", err)
		}
	}
	isActive := true
	if req.IsActive != nil {
		isActive = *req.IsActive
	}
	rec := model.IMCallbackConfigRecord{
		IMCallbackConfig: model.IMCallbackConfig{
			CallbackKey:          key,
			Name:                 name,
			Provider:             provider,
			ExpectedTenantID:     tenant,
			HasSigningSecret:     true,
			HasVerificationToken: verCT != "",
			IsActive:             isActive,
		},
		SigningSecretCiphertext:     sigCT,
		SigningSecretKeyID:          sigKeyID,
		VerificationTokenCiphertext: verCT,
		VerificationTokenKeyID:      verKeyID,
	}
	return s.repo.CreateIMCallbackConfigWithAudit(ctx, actor.ID, rec, s.clock.Now().UTC())
}

func (s *IMCallbackService) UpdateConfig(ctx context.Context, actor AuthenticatedUser, id uint64, req model.IMCallbackConfigUpdateRequest) (model.IMCallbackConfig, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.IMCallbackConfig{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.IMCallbackConfig{}, fmt.Errorf("%w: im callback id must be positive", ErrValidationFailed)
	}
	if req.Name == nil && req.ExpectedTenantID == nil && req.SigningSecret == nil && !req.VerificationTokenSet && req.IsActive == nil {
		return model.IMCallbackConfig{}, fmt.Errorf("%w: at least one mutable field must be provided", ErrValidationFailed)
	}
	existing, err := s.repo.GetIMCallbackConfigByID(ctx, id)
	if err != nil {
		return model.IMCallbackConfig{}, err
	}
	next := *existing
	if req.Name != nil {
		v, vErr := model.ValidateIMCallbackName(*req.Name)
		if vErr != nil {
			return model.IMCallbackConfig{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		next.Name = v
	}
	if req.ExpectedTenantID != nil {
		v, vErr := model.ValidateIMTenantID(*req.ExpectedTenantID)
		if vErr != nil {
			return model.IMCallbackConfig{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		next.ExpectedTenantID = v
	}
	if req.SigningSecret != nil {
		if s.keyring == nil {
			return model.IMCallbackConfig{}, errors.New("credential encryption keyring is required")
		}
		v, vErr := model.ValidateIMSecret("signingSecret", *req.SigningSecret, true)
		if vErr != nil {
			return model.IMCallbackConfig{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
		}
		ct, keyID, encErr := s.keyring.Encrypt(IMCallbackSigningSecretAAD(existing.CallbackKey), v)
		if encErr != nil {
			return model.IMCallbackConfig{}, fmt.Errorf("encrypt IM signing secret: %w", encErr)
		}
		next.SigningSecretCiphertext = ct
		next.SigningSecretKeyID = keyID
		next.HasSigningSecret = true
	}
	if req.VerificationTokenSet {
		if req.VerificationToken == nil || strings.TrimSpace(*req.VerificationToken) == "" {
			next.VerificationTokenCiphertext = ""
			next.VerificationTokenKeyID = ""
			next.HasVerificationToken = false
		} else {
			if s.keyring == nil {
				return model.IMCallbackConfig{}, errors.New("credential encryption keyring is required")
			}
			v, vErr := model.ValidateIMSecret("verificationToken", *req.VerificationToken, false)
			if vErr != nil {
				return model.IMCallbackConfig{}, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
			}
			ct, keyID, encErr := s.keyring.Encrypt(IMCallbackVerificationTokenAAD(existing.CallbackKey), v)
			if encErr != nil {
				return model.IMCallbackConfig{}, fmt.Errorf("encrypt IM verification token: %w", encErr)
			}
			next.VerificationTokenCiphertext = ct
			next.VerificationTokenKeyID = keyID
			next.HasVerificationToken = true
		}
	}
	if req.IsActive != nil {
		next.IsActive = *req.IsActive
	}
	return s.repo.UpdateIMCallbackConfigWithAudit(ctx, actor.ID, next, req.ExpectedVersion, s.clock.Now().UTC())
}

func (s *IMCallbackService) DeleteConfig(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if actor.ID == 0 || !isAdmin(actor) {
		return ErrQueryCredentialForbidden
	}
	if id == 0 {
		return fmt.Errorf("%w: im callback id must be positive", ErrValidationFailed)
	}
	return s.repo.DeleteIMCallbackConfigWithAudit(ctx, actor.ID, id)
}

func (s *IMCallbackService) RewrapAll(ctx context.Context, actor AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.QueryCredentialSecretRewrapResult{}, ErrQueryCredentialForbidden
	}
	if s.keyring == nil {
		return model.QueryCredentialSecretRewrapResult{}, errors.New("credential encryption keyring is required")
	}
	primaryKeyID := s.keyring.PrimaryKeyID()
	return s.repo.RewrapIMCallbackSecretsWithAudit(ctx, primaryKeyID, actor.ID, func(row IMCallbackRewrapRow) (string, string, string, string, bool, error) {
		return RewrapIMCallbackRow(s.keyring, row)
	})
}

// RewrapIMCallbackRow re-encrypts signing and optional verification ciphertexts
// for one im_callback_configs row onto keyring.PrimaryKeyID().
func RewrapIMCallbackRow(keyring *credvault.Keyring, row IMCallbackRewrapRow) (sigCT, sigKeyID, verCT, verKeyID string, changed bool, err error) {
	primaryKeyID := keyring.PrimaryKeyID()
	sigCT, sigKeyID = row.SigningSecretCiphertext, row.SigningSecretKeyID
	verCT, verKeyID = row.VerificationTokenCiphertext, row.VerificationTokenKeyID

	newSig, sigRewrapped, rErr := keyring.Rewrap(IMCallbackSigningSecretAAD(row.CallbackKey), row.SigningSecretCiphertext)
	if rErr != nil {
		return "", "", "", "", false, fmt.Errorf("rewrap im_callback_configs %d signing secret: failed to decrypt or re-encrypt", row.ID)
	}
	if sigRewrapped || row.SigningSecretKeyID != primaryKeyID {
		sigCT = newSig
		sigKeyID = primaryKeyID
		changed = true
	}
	if row.VerificationTokenCiphertext != "" {
		newVer, verRewrapped, vErr := keyring.Rewrap(IMCallbackVerificationTokenAAD(row.CallbackKey), row.VerificationTokenCiphertext)
		if vErr != nil {
			return "", "", "", "", false, fmt.Errorf("rewrap im_callback_configs %d verification token: failed to decrypt or re-encrypt", row.ID)
		}
		if verRewrapped || row.VerificationTokenKeyID != primaryKeyID {
			verCT = newVer
			verKeyID = primaryKeyID
			changed = true
		}
	}
	return sigCT, sigKeyID, verCT, verKeyID, changed, nil
}

func (s *IMCallbackService) ListIdentities(ctx context.Context, actor AuthenticatedUser, userID *uint64, provider string) ([]model.UserIMIdentity, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return nil, ErrQueryCredentialForbidden
	}
	if userID != nil && *userID == 0 {
		return nil, fmt.Errorf("%w: userId must be positive", ErrValidationFailed)
	}
	cleanProvider := ""
	if strings.TrimSpace(provider) != "" {
		p, err := model.ValidateIMProvider(provider)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		cleanProvider = p
	}
	items, err := s.repo.ListUserIMIdentities(ctx, userID, cleanProvider)
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []model.UserIMIdentity{}, nil
	}
	return items, nil
}

func (s *IMCallbackService) CreateIdentity(ctx context.Context, actor AuthenticatedUser, req model.UserIMIdentityCreateRequest) (model.UserIMIdentity, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.UserIMIdentity{}, ErrQueryCredentialForbidden
	}
	if req.UserID == 0 {
		return model.UserIMIdentity{}, fmt.Errorf("%w: userId must be positive", ErrValidationFailed)
	}
	provider, err := model.ValidateIMProvider(req.Provider)
	if err != nil {
		return model.UserIMIdentity{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	tenant, err := model.ValidateIMTenantID(req.ExternalTenantID)
	if err != nil {
		return model.UserIMIdentity{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	extUser, err := model.ValidateIMExternalUserID(req.ExternalUserID)
	if err != nil {
		return model.UserIMIdentity{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	handle, err := model.ValidateIMDisplayHandle(req.DisplayHandle)
	if err != nil {
		return model.UserIMIdentity{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	req.Provider = provider
	req.ExternalTenantID = tenant
	req.ExternalUserID = extUser
	req.DisplayHandle = handle
	return s.repo.CreateUserIMIdentityWithAudit(ctx, actor.ID, req, s.clock.Now().UTC())
}

func (s *IMCallbackService) DeleteIdentity(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if actor.ID == 0 || !isAdmin(actor) {
		return ErrQueryCredentialForbidden
	}
	if id == 0 {
		return fmt.Errorf("%w: im identity id must be positive", ErrValidationFailed)
	}
	return s.repo.DeleteUserIMIdentityWithAudit(ctx, actor.ID, id)
}

// ProcessCallback executes the full zero-trust IM callback pipeline:
// constant-time lookup + rate limit + raw-body crypto verification + replay
// nonce insertion + admin-verified identity lookup + live user/role/MFA/scope
// checks + ADR-7 hard non-production approval dispatch.
func (s *IMCallbackService) ProcessCallback(
	ctx context.Context,
	clientIP string,
	callbackKey string,
	headers IMCallbackHeaders,
	rawBody []byte,
) (res model.IMCallbackActionResult, retErr error) {
	provider := inferIMProviderFromHeaders(headers)
	defer func() {
		if s == nil || s.onCallback == nil {
			return
		}
		switch {
		case retErr == nil:
			s.onCallback(provider, "succeeded")
		case errors.Is(retErr, ErrIMCallbackReplayed):
			s.onCallback(provider, "replayed")
		case errors.Is(retErr, ErrIMCallbackUnauthorized):
			s.onCallback(provider, "unauthorized")
		case errors.Is(retErr, ErrIMCallbackProductionForbidden):
			s.onCallback(provider, "production_forbidden")
		case errors.Is(retErr, ErrIMCallbackRateLimited):
			s.onCallback(provider, "rate_limited")
		default:
			s.onCallback(provider, "rejected")
		}
	}()
	now := s.clock.Now().UTC().Truncate(time.Microsecond)

	checkAuthFailureRateLimit := func(knownKey bool) error {
		if s.rateLimiter == nil {
			return ErrIMCallbackUnauthorized
		}
		ipKey := prefixedIPRateLimitKey("imfailip:", clientIP)
		if allowed, err := s.rateLimiter.CheckAlertIngestBucket(ctx, ipKey, model.IMCallbackFailedAuthLimitPerMn, time.Minute, now); err == nil && !allowed {
			return ErrIMCallbackRateLimited
		}
		if knownKey {
			pairKey := prefixedPairRateLimitKey("imfail:", clientIP, callbackKey)
			if allowed, err := s.rateLimiter.CheckAlertIngestBucket(ctx, pairKey, model.IMCallbackFailedAuthLimitPerMn, time.Minute, now); err == nil && !allowed {
				return ErrIMCallbackRateLimited
			}
		}
		return ErrIMCallbackUnauthorized
	}

	key, err := model.ValidateIMCallbackKey(callbackKey)
	if err != nil {
		_ = subtle.ConstantTimeCompare(fixedDummyIMDigest[:], fixedDummyIMDigest[:])
		return model.IMCallbackActionResult{}, checkAuthFailureRateLimit(false)
	}
	rec, err := s.repo.GetIMCallbackConfigByKey(ctx, key)
	if err != nil {
		_ = subtle.ConstantTimeCompare(fixedDummyIMDigest[:], fixedDummyIMDigest[:])
		if errors.Is(err, ErrIMCallbackConfigNotFound) {
			return model.IMCallbackActionResult{}, checkAuthFailureRateLimit(false)
		}
		return model.IMCallbackActionResult{}, err
	}
	if rec != nil && rec.Provider != "" {
		provider = rec.Provider
	}
	if rec == nil || !rec.IsActive || s.keyring == nil {
		_ = subtle.ConstantTimeCompare(fixedDummyIMDigest[:], fixedDummyIMDigest[:])
		return model.IMCallbackActionResult{}, checkAuthFailureRateLimit(rec != nil)
	}

	signingSecret, decErr := s.keyring.Decrypt(IMCallbackSigningSecretAAD(rec.CallbackKey), rec.SigningSecretCiphertext)
	if decErr != nil || signingSecret == "" {
		return model.IMCallbackActionResult{}, checkAuthFailureRateLimit(true)
	}
	var verificationToken string
	if rec.VerificationTokenCiphertext != "" {
		verificationToken, decErr = s.keyring.Decrypt(IMCallbackVerificationTokenAAD(rec.CallbackKey), rec.VerificationTokenCiphertext)
		if decErr != nil {
			return model.IMCallbackActionResult{}, checkAuthFailureRateLimit(true)
		}
	}

	parsed, parseErr := VerifyAndParseIMCallback(rec.Provider, signingSecret, verificationToken, rec.ExpectedTenantID, headers, rawBody, now)
	if parseErr != nil {
		if errors.Is(parseErr, ErrIMCallbackUnauthorized) {
			return model.IMCallbackActionResult{}, checkAuthFailureRateLimit(true)
		}
		return model.IMCallbackActionResult{}, parseErr
	}

	if s.rateLimiter != nil {
		cbKey := fmt.Sprintf("imcb:%d", rec.ID)
		if allowed, rlErr := s.rateLimiter.CheckAlertIngestBucket(ctx, cbKey, model.IMCallbackRateLimitPerMin, time.Minute, now); rlErr == nil && !allowed {
			return model.IMCallbackActionResult{}, ErrIMCallbackRateLimited
		}
	}

	_ = s.repo.TouchIMCallbackLastReceived(ctx, rec.ID, now)

	if parsed.IsChallenge {
		return model.IMCallbackActionResult{
			Status:    "verified",
			Provider:  rec.Provider,
			Challenge: parsed.Challenge,
		}, nil
	}

	// Atomic HA replay protection via im_callback_nonces.
	nonceDigest := sha256.Sum256([]byte(parsed.NonceSeed))
	inserted, err := s.repo.RecordIMCallbackNonce(ctx, rec.ID, nonceDigest, now.Add(model.IMCallbackNonceTTL), now)
	if err != nil {
		return model.IMCallbackActionResult{}, err
	}
	if !inserted {
		return model.IMCallbackActionResult{}, ErrIMCallbackReplayed
	}

	// Resolve admin-verified IM identity binding strictly within expected_tenant_id (ADR-6).
	binding, err := s.repo.FindUserIMIdentityByExternal(ctx, rec.Provider, rec.ExpectedTenantID, parsed.ExternalUserID)
	if err != nil {
		if errors.Is(err, ErrIMIdentityNotFound) {
			return model.IMCallbackActionResult{}, ErrIMIdentityNotBound
		}
		return model.IMCallbackActionResult{}, err
	}
	if binding == nil || binding.UserID == 0 {
		return model.IMCallbackActionResult{}, ErrIMIdentityNotBound
	}

	// Reload LIVE operator state (is_active, role, MFA policy, AccessScope).
	if s.users == nil || s.approvals == nil {
		return model.IMCallbackActionResult{}, errors.New("im callback dependencies are not configured")
	}
	liveUser, err := s.users.FindByIDContext(ctx, binding.UserID)
	if err != nil {
		return model.IMCallbackActionResult{}, err
	}
	if liveUser == nil || !liveUser.IsActive || liveUser.RoleName == "viewer" {
		return model.IMCallbackActionResult{}, ErrIMActorForbidden
	}
	accessMode := liveUser.AccessMode
	if accessMode == "" {
		accessMode = model.AccessModeGlobal
	}
	scope := liveUser.AccessScope
	if liveUser.RoleName == "admin" || accessMode != model.AccessModeScoped {
		scope = model.UnrestrictedAccessScope()
	}
	actor := AuthenticatedUser{
		ID:             liveUser.ID,
		Role:           liveUser.RoleName,
		Email:          liveUser.Email,
		AccessMode:     accessMode,
		MFAEnrolled:    liveUser.MFAEnrolled,
		SecurityPolicy: liveUser.SecurityPolicy,
		AccessScope:    scope,
	}
	if actor.RequiresMFAEnrollment() {
		return model.IMCallbackActionResult{}, ErrMFAEnrollmentRequired
	}

	scopedCtx := model.WithAccessScope(ctx, actor.AccessScope)
	scopedCtx = WithActorMFAState(scopedCtx, actor.MFAEnrolled, actor.SecurityPolicy.RequireMFAForProductionAccess)
	scopedCtx = WithAuthenticatedActor(scopedCtx, actor)
	if parsed.StepOrder > 0 {
		scopedCtx = WithExpectedApprovalStageOrder(scopedCtx, parsed.StepOrder)
	}

	extHash := sha256.Sum256([]byte(rec.Provider + ":" + rec.ExpectedTenantID + ":" + parsed.ExternalUserID))
	auditCtx := IMApprovalAuditContext{
		Provider:           rec.Provider,
		CallbackConfigID:   rec.ID,
		ExternalUserIDHash: hex.EncodeToString(extHash[:16]),
		StepOrder:          parsed.StepOrder,
	}

	var outcome string
	switch parsed.EntityType {
	case model.IMCallbackEntityChangeRequest:
		outcome, err = s.approvals.ProcessIMChangeDecision(scopedCtx, actor, parsed.EntityID, parsed.ExpectedVersion, parsed.Action, parsed.Reason, auditCtx, now)
	case model.IMCallbackEntityRunbookExecution:
		outcome, err = s.approvals.ProcessIMRunbookExecutionDecision(scopedCtx, actor, parsed.EntityID, parsed.Action, parsed.Reason, auditCtx, now)
	case model.IMCallbackEntityQueryAccessRequest:
		outcome, err = s.approvals.ProcessIMQueryAccessDecision(scopedCtx, actor, parsed.EntityID, parsed.ExpectedVersion, parsed.Action, parsed.Reason, auditCtx, now)
	case model.IMCallbackEntityDataExportTicket:
		outcome, err = s.approvals.ProcessIMDataExportDecision(scopedCtx, actor, parsed.EntityID, parsed.ExpectedVersion, parsed.Action, parsed.Reason, auditCtx, now)
	default:
		return model.IMCallbackActionResult{}, ErrIMCallbackProductionForbidden
	}
	if err != nil {
		return model.IMCallbackActionResult{}, err
	}

	return model.IMCallbackActionResult{
		Status:     "processed",
		Provider:   rec.Provider,
		EntityType: parsed.EntityType,
		EntityID:   parsed.EntityID,
		Action:     parsed.Action,
		Outcome:    outcome,
		Message:    fmt.Sprintf("%s %d %s via %s", parsed.EntityType, parsed.EntityID, outcome, rec.Provider),
	}, nil
}

func generateRandomKey43() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate random key: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

func prefixedIPRateLimitKey(prefix, clientIP string) string {
	sum := sha256.Sum256([]byte(normalizeRateLimitClientIP(clientIP)))
	return prefix + hex.EncodeToString(sum[:])[:48]
}

func prefixedPairRateLimitKey(prefix, clientIP, key string) string {
	sum := sha256.Sum256([]byte(normalizeRateLimitClientIP(clientIP) + "\x00" + strings.TrimSpace(key)))
	return prefix + hex.EncodeToString(sum[:])[:48]
}

func inferIMProviderFromHeaders(h IMCallbackHeaders) string {
	switch {
	case h.SlackSignature != "" || h.SlackTimestamp != "":
		return model.IMProviderSlack
	case h.LarkSignature != "" || h.LarkTimestamp != "":
		return model.IMProviderFeishu
	case h.WeComMsgSignature != "" || h.WeComHMACSignature != "":
		return model.IMProviderWeCom
	case h.DingTalkSign != "" || h.DingTalkBodySignature != "":
		return model.IMProviderDingTalk
	default:
		return "unknown"
	}
}
