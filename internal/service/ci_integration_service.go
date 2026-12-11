package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
)

var (
	// ErrCIIntegrationNotFound indicates the CI integration does not exist.
	ErrCIIntegrationNotFound = errors.New("CI integration not found")
	// ErrCIIntegrationInUse indicates historical deployments reference this integration.
	ErrCIIntegrationInUse = errors.New("CI integration has recorded deployment receipts and cannot be deleted; disable it instead")
	// ErrCIIntegrationVersionConflict indicates an optimistic concurrency conflict on update.
	ErrCIIntegrationVersionConflict = errors.New("CI integration version conflict")
	// ErrCIWebhookUnauthorized collapses unknown/inactive/invalid-secret failures to uniform 401.
	ErrCIWebhookUnauthorized = errors.New("invalid CI webhook credentials or signature")
	// ErrCIWebhookRateLimited indicates the inbound CI webhook rate limit was exceeded.
	ErrCIWebhookRateLimited = errors.New("CI webhook rate limit exceeded")
	// ErrCICorrelationFailed indicates the CI payload could not correlate uniquely to an active in-bounds service CI.
	ErrCICorrelationFailed = errors.New("CI webhook could not correlate to a unique active service CI within allowed bounds")
	// ErrCIChangeScopeMismatch indicates the linked change request does not match the correlated service and environment.
	ErrCIChangeScopeMismatch = errors.New("linked change request does not match the deployed service and environment")
)

// CIIntegrationRewrapRow carries encrypted secret fields for one ci_integrations row during vault rewrap.
type CIIntegrationRewrapRow struct {
	ID               uint64
	IntegrationKey   string
	SecretCiphertext string
	SecretKeyID      string
}

// CIIntegrationRepository persists ci_integrations and executes atomic CI receipt transactions.
type CIIntegrationRepository interface {
	ListCIIntegrations(ctx context.Context) ([]model.CIIntegration, error)
	GetCIIntegrationByID(ctx context.Context, id uint64) (*model.CIIntegrationRecord, error)
	GetCIIntegrationByKey(ctx context.Context, integrationKey string) (*model.CIIntegrationRecord, error)
	CreateCIIntegrationWithAudit(ctx context.Context, actorUserID uint64, rec model.CIIntegrationRecord, now time.Time) (model.CIIntegration, error)
	UpdateCIIntegrationWithAudit(ctx context.Context, actorUserID uint64, id uint64, req model.CIIntegrationUpdateRequest, now time.Time) (model.CIIntegration, error)
	DeleteCIIntegrationWithAudit(ctx context.Context, actorUserID, id uint64) error
	RewrapCIIntegrationSecretsWithAudit(
		ctx context.Context,
		primaryKeyID string,
		actorUserID uint64,
		rewrapFn func(row CIIntegrationRewrapRow) (secretCT, secretKeyID string, changed bool, err error),
	) (model.QueryCredentialSecretRewrapResult, error)
	ProcessCIWebhookTx(ctx context.Context, rec model.CIIntegrationRecord, ev NormalizedCIEvent, now time.Time) (model.CIWebhookReceiptResult, error)
}

// CIIntegrationService manages admin CI/CD integrations, Vault key rewrapping,
// and hardened public deployment/change receipt intake.
type CIIntegrationService struct {
	repo        CIIntegrationRepository
	rateLimiter AlertIngestRateLimitStore
	keyring     *credvault.Keyring
	clock       Clock
	onWebhook   func(provider, result string)
}

// WithMetricsObserver attaches a low-cardinality metric hook for inbound CI webhook outcomes.
func (s *CIIntegrationService) WithMetricsObserver(fn func(provider, result string)) *CIIntegrationService {
	if s != nil {
		s.onWebhook = fn
	}
	return s
}

// NewCIIntegrationService constructs a CIIntegrationService.
func NewCIIntegrationService(
	repo CIIntegrationRepository,
	rateLimiter AlertIngestRateLimitStore,
	keyring *credvault.Keyring,
	clock Clock,
) *CIIntegrationService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &CIIntegrationService{
		repo:        repo,
		rateLimiter: rateLimiter,
		keyring:     keyring,
		clock:       clock,
	}
}

// CIIntegrationSecretAAD returns the domain-separated Vault GCM AAD for ci_integrations secrets.
func CIIntegrationSecretAAD(integrationKey string) string {
	return "ci-integration-secret:" + integrationKey
}

func (s *CIIntegrationService) List(ctx context.Context, actor AuthenticatedUser) ([]model.CIIntegration, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return nil, ErrQueryCredentialForbidden
	}
	items, err := s.repo.ListCIIntegrations(ctx)
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []model.CIIntegration{}, nil
	}
	return items, nil
}

func (s *CIIntegrationService) Get(ctx context.Context, actor AuthenticatedUser, id uint64) (model.CIIntegration, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.CIIntegration{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.CIIntegration{}, fmt.Errorf("%w: CI integration id must be positive", ErrValidationFailed)
	}
	rec, err := s.repo.GetCIIntegrationByID(ctx, id)
	if err != nil {
		return model.CIIntegration{}, err
	}
	return rec.CIIntegration, nil
}

func (s *CIIntegrationService) Create(ctx context.Context, actor AuthenticatedUser, req model.CIIntegrationCreateRequest) (model.CIIntegrationWithSecret, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.CIIntegrationWithSecret{}, ErrQueryCredentialForbidden
	}
	if s.keyring == nil {
		return model.CIIntegrationWithSecret{}, errors.New("credential encryption keyring is required")
	}
	name, err := model.ValidateCIIntegrationName(req.Name)
	if err != nil {
		return model.CIIntegrationWithSecret{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	provider, err := model.ValidateCIProvider(req.Provider)
	if err != nil {
		return model.CIIntegrationWithSecret{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if err := validateOptionalPositiveID("allowedEnvironmentId", req.AllowedEnvironmentID); err != nil {
		return model.CIIntegrationWithSecret{}, err
	}
	if err := validateOptionalPositiveID("defaultEnvironmentId", req.DefaultEnvironmentID); err != nil {
		return model.CIIntegrationWithSecret{}, err
	}
	if err := validateOptionalPositiveID("defaultTeamId", req.DefaultTeamID); err != nil {
		return model.CIIntegrationWithSecret{}, err
	}
	var prefixPtr *string
	if req.AllowedSourceURLPrefix != nil {
		pfx, pErr := model.ValidateSourceURLPrefix(*req.AllowedSourceURLPrefix)
		if pErr != nil {
			return model.CIIntegrationWithSecret{}, fmt.Errorf("%w: %v", ErrValidationFailed, pErr)
		}
		if pfx != "" {
			prefixPtr = &pfx
		}
	}

	key, err := generateRandomKey43()
	if err != nil {
		return model.CIIntegrationWithSecret{}, err
	}
	var rawSecret [32]byte
	if _, err := rand.Read(rawSecret[:]); err != nil {
		return model.CIIntegrationWithSecret{}, fmt.Errorf("generate CI integration secret: %w", err)
	}
	secret := model.CIIntegrationSecretPrefix + hex.EncodeToString(rawSecret[:])
	digest := sha256.Sum256([]byte(secret))
	ct, keyID, err := s.keyring.Encrypt(CIIntegrationSecretAAD(key), secret)
	if err != nil {
		return model.CIIntegrationWithSecret{}, fmt.Errorf("encrypt CI integration secret: %w", err)
	}

	isActive := true
	if req.IsActive != nil {
		isActive = *req.IsActive
	}
	rec := model.CIIntegrationRecord{
		CIIntegration: model.CIIntegration{
			IntegrationKey:              key,
			Name:                        name,
			Provider:                    provider,
			AllowedEnvironmentID:        req.AllowedEnvironmentID,
			DefaultEnvironmentID:        req.DefaultEnvironmentID,
			DefaultTeamID:               req.DefaultTeamID,
			AllowedSourceURLPrefix:      prefixPtr,
			AutoCreateIncidentOnFailure: req.AutoCreateIncidentOnFailure,
			IsActive:                    isActive,
		},
		SecretSHA256:     digest,
		SecretCiphertext: ct,
		SecretKeyID:      keyID,
	}
	created, err := s.repo.CreateCIIntegrationWithAudit(ctx, actor.ID, rec, s.clock.Now().UTC())
	if err != nil {
		return model.CIIntegrationWithSecret{}, err
	}
	return model.CIIntegrationWithSecret{
		Integration: created,
		Secret:      secret,
	}, nil
}

func (s *CIIntegrationService) Update(ctx context.Context, actor AuthenticatedUser, id uint64, req model.CIIntegrationUpdateRequest) (model.CIIntegration, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.CIIntegration{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.CIIntegration{}, fmt.Errorf("%w: CI integration id must be positive", ErrValidationFailed)
	}
	if req.Name == nil && !req.AllowedEnvironmentIDSet && !req.DefaultEnvironmentIDSet &&
		!req.DefaultTeamIDSet && !req.AllowedSourceURLPrefixSet &&
		req.AutoCreateIncidentOnFailure == nil && req.IsActive == nil {
		return model.CIIntegration{}, fmt.Errorf("%w: at least one mutable field must be provided", ErrValidationFailed)
	}
	if req.Name != nil {
		v, err := model.ValidateCIIntegrationName(*req.Name)
		if err != nil {
			return model.CIIntegration{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.Name = &v
	}
	if req.AllowedEnvironmentIDSet {
		if err := validateOptionalPositiveID("allowedEnvironmentId", req.AllowedEnvironmentID); err != nil {
			return model.CIIntegration{}, err
		}
	}
	if req.DefaultEnvironmentIDSet {
		if err := validateOptionalPositiveID("defaultEnvironmentId", req.DefaultEnvironmentID); err != nil {
			return model.CIIntegration{}, err
		}
	}
	if req.DefaultTeamIDSet {
		if err := validateOptionalPositiveID("defaultTeamId", req.DefaultTeamID); err != nil {
			return model.CIIntegration{}, err
		}
	}
	if req.AllowedSourceURLPrefixSet && req.AllowedSourceURLPrefix != nil {
		pfx, err := model.ValidateSourceURLPrefix(*req.AllowedSourceURLPrefix)
		if err != nil {
			return model.CIIntegration{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		if pfx == "" {
			req.AllowedSourceURLPrefix = nil
		} else {
			req.AllowedSourceURLPrefix = &pfx
		}
	}
	return s.repo.UpdateCIIntegrationWithAudit(ctx, actor.ID, id, req, s.clock.Now().UTC())
}

func (s *CIIntegrationService) Delete(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if actor.ID == 0 || !isAdmin(actor) {
		return ErrQueryCredentialForbidden
	}
	if id == 0 {
		return fmt.Errorf("%w: CI integration id must be positive", ErrValidationFailed)
	}
	return s.repo.DeleteCIIntegrationWithAudit(ctx, actor.ID, id)
}

func (s *CIIntegrationService) RewrapAll(ctx context.Context, actor AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.QueryCredentialSecretRewrapResult{}, ErrQueryCredentialForbidden
	}
	if s.keyring == nil {
		return model.QueryCredentialSecretRewrapResult{}, errors.New("credential encryption keyring is required")
	}
	primaryKeyID := s.keyring.PrimaryKeyID()
	return s.repo.RewrapCIIntegrationSecretsWithAudit(ctx, primaryKeyID, actor.ID, func(row CIIntegrationRewrapRow) (string, string, bool, error) {
		return RewrapCIIntegrationRow(s.keyring, row)
	})
}

// RewrapCIIntegrationRow re-encrypts one ci_integrations row onto keyring.PrimaryKeyID().
func RewrapCIIntegrationRow(keyring *credvault.Keyring, row CIIntegrationRewrapRow) (string, string, bool, error) {
	primaryKeyID := keyring.PrimaryKeyID()
	newCT, rewrapped, err := keyring.Rewrap(CIIntegrationSecretAAD(row.IntegrationKey), row.SecretCiphertext)
	if err != nil {
		return "", "", false, fmt.Errorf("rewrap ci_integrations %d secret: failed to decrypt or re-encrypt", row.ID)
	}
	if !rewrapped && row.SecretKeyID == primaryKeyID {
		return row.SecretCiphertext, primaryKeyID, false, nil
	}
	return newCT, primaryKeyID, true, nil
}

// ProcessWebhook authenticates, rate-limits, parses, validates sourceUrl bounds,
// and executes the atomic CI/CD deployment & change-transition transaction.
func (s *CIIntegrationService) ProcessWebhook(
	ctx context.Context,
	clientIP string,
	integrationKey string,
	headers CIWebhookHeaders,
	rawBody []byte,
) (res model.CIWebhookReceiptResult, retErr error) {
	provider := model.CIProviderGeneric
	defer func() {
		if s == nil || s.onWebhook == nil {
			return
		}
		switch {
		case retErr == nil:
			s.onWebhook(provider, "succeeded")
		case errors.Is(retErr, ErrCIWebhookUnauthorized):
			s.onWebhook(provider, "unauthorized")
		case errors.Is(retErr, ErrCICorrelationFailed):
			s.onWebhook(provider, "correlation_failed")
		case errors.Is(retErr, ErrChangeFreezeActive) || errors.Is(retErr, ErrChangeFreezeOverrideDenied):
			s.onWebhook(provider, "freeze_blocked")
		case errors.Is(retErr, ErrCIWebhookRateLimited):
			s.onWebhook(provider, "rate_limited")
		default:
			s.onWebhook(provider, "rejected")
		}
	}()
	now := s.clock.Now().UTC().Truncate(time.Microsecond)

	checkAuthFailureRateLimit := func(knownKey bool) error {
		if s.rateLimiter == nil {
			return ErrCIWebhookUnauthorized
		}
		ipKey := prefixedIPRateLimitKey("cifailip:", clientIP)
		if allowed, err := s.rateLimiter.CheckAlertIngestBucket(ctx, ipKey, model.CIWebhookFailedAuthLimitPerMin, time.Minute, now); err == nil && !allowed {
			return ErrCIWebhookRateLimited
		}
		if knownKey {
			pairKey := prefixedPairRateLimitKey("cifail:", clientIP, integrationKey)
			if allowed, err := s.rateLimiter.CheckAlertIngestBucket(ctx, pairKey, model.CIWebhookFailedAuthLimitPerMin, time.Minute, now); err == nil && !allowed {
				return ErrCIWebhookRateLimited
			}
		}
		return ErrCIWebhookUnauthorized
	}

	key, err := model.ValidateCIIntegrationKey(integrationKey)
	if err != nil {
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		return model.CIWebhookReceiptResult{}, checkAuthFailureRateLimit(false)
	}
	rec, err := s.repo.GetCIIntegrationByKey(ctx, key)
	if err != nil {
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		if errors.Is(err, ErrCIIntegrationNotFound) {
			return model.CIWebhookReceiptResult{}, checkAuthFailureRateLimit(false)
		}
		return model.CIWebhookReceiptResult{}, err
	}
	if rec != nil && rec.Provider != "" {
		provider = rec.Provider
	}
	if rec == nil || !rec.IsActive || s.keyring == nil {
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		return model.CIWebhookReceiptResult{}, checkAuthFailureRateLimit(rec != nil)
	}

	secretPlain, decErr := s.keyring.Decrypt(CIIntegrationSecretAAD(rec.IntegrationKey), rec.SecretCiphertext)
	if decErr != nil || secretPlain == "" {
		return model.CIWebhookReceiptResult{}, checkAuthFailureRateLimit(true)
	}
	if !VerifyCIWebhookAuth(rec, secretPlain, headers, rawBody, now) {
		return model.CIWebhookReceiptResult{}, checkAuthFailureRateLimit(true)
	}

	if s.rateLimiter != nil {
		ciKey := fmt.Sprintf("ci:%d", rec.ID)
		if allowed, rlErr := s.rateLimiter.CheckAlertIngestBucket(ctx, ciKey, model.CIWebhookRateLimitPerMin, time.Minute, now); rlErr == nil && !allowed {
			return model.CIWebhookReceiptResult{}, ErrCIWebhookRateLimited
		}
	}

	ev, err := ParseCIWebhookPayload(rec.Provider, headers, rawBody, now)
	if err != nil {
		return model.CIWebhookReceiptResult{}, err
	}

	if rec.AllowedSourceURLPrefix != nil && *rec.AllowedSourceURLPrefix != "" {
		if !model.MatchesAllowedSourceURLPrefix(ev.SourceURL, *rec.AllowedSourceURLPrefix) {
			return model.CIWebhookReceiptResult{}, fmt.Errorf("%w: sourceUrl does not match configured allowedSourceUrlPrefix", ErrValidationFailed)
		}
	}

	return s.repo.ProcessCIWebhookTx(ctx, *rec, ev, now)
}
