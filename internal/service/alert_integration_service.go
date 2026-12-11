package service

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
)

var (
	// ErrAlertIntegrationNotFound indicates the alert integration ID does not exist.
	ErrAlertIntegrationNotFound = errors.New("alert integration not found")
	// ErrAlertIntegrationKeyConflict indicates a duplicate integrationKey.
	ErrAlertIntegrationKeyConflict = errors.New("alert integration key already exists")
	// ErrAlertIntegrationInUse indicates an integration has historical alerts and cannot be deleted.
	ErrAlertIntegrationInUse = errors.New("alert integration has recorded alerts and cannot be deleted; disable it instead")
	// ErrAlertSilenceNotFound indicates the silence ID does not exist or is outside caller scope.
	ErrAlertSilenceNotFound = errors.New("alert silence not found")
	// ErrIncidentNotFound indicates the incident ID does not exist or is outside caller scope.
	ErrIncidentNotFound = errors.New("incident not found")
	// ErrIncidentInvalidTransition indicates a disallowed incident status transition.
	ErrIncidentInvalidTransition = errors.New("invalid incident status transition")
	// ErrAlertIngestUnauthorized indicates missing, inactive, or invalid integration credentials.
	ErrAlertIngestUnauthorized = errors.New("invalid alert integration credentials")
	// ErrAlertIngestRateLimited indicates the alert intake rate limit was exceeded.
	ErrAlertIngestRateLimited = errors.New("alert intake rate limit exceeded")
)

// fixedDummySHA256 ensures constant-time compare executes identically even when
// an integrationKey is malformed, unknown, or disabled ([W1-P0-2]).
var fixedDummySHA256 = sha256.Sum256([]byte("controlhub-alert-integration-dummy-secret"))

// AlertIntegrationRepository persists inbound alert integrations with atomic audits.
type AlertIntegrationRepository interface {
	ListAlertIntegrations(ctx context.Context) ([]model.AlertIntegration, error)
	GetAlertIntegrationByID(ctx context.Context, id uint64) (*model.AlertIntegration, error)
	GetAlertIntegrationByKey(ctx context.Context, integrationKey string) (*model.AlertIntegrationRecord, error)
	CreateAlertIntegrationWithAudit(
		ctx context.Context,
		actorUserID uint64,
		integrationKey string,
		req model.AlertIntegrationCreateRequest,
		secretSHA256 [32]byte,
		secretCiphertext string,
	) (model.AlertIntegration, error)
	UpdateAlertIntegrationWithAudit(ctx context.Context, actorUserID, id uint64, req model.AlertIntegrationUpdateRequest) (model.AlertIntegration, error)
	DeleteAlertIntegrationWithAudit(ctx context.Context, actorUserID, id uint64) error
	RotateAlertIntegrationSecretWithAudit(ctx context.Context, actorUserID, id uint64, secretSHA256 [32]byte, secretCiphertext string) (model.AlertIntegration, error)
}

// AlertIntegrationService manages admin-owned inbound alert channels and verifies
// per-integration secrets using constant-time binary SHA-256 / HMAC-SHA256 comparison.
type AlertIntegrationService struct {
	repo    AlertIntegrationRepository
	keyring *credvault.Keyring
	clock   Clock
}

// NewAlertIntegrationService constructs an AlertIntegrationService backed by repo
// and an optional AAD-bound AES-256-GCM keyring for HMAC secret encryption.
func NewAlertIntegrationService(repo AlertIntegrationRepository, keyring *credvault.Keyring, clock Clock) *AlertIntegrationService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &AlertIntegrationService{repo: repo, keyring: keyring, clock: clock}
}

// List returns all configured alert integrations without secret digests or ciphertexts.
func (s *AlertIntegrationService) List(ctx context.Context) ([]model.AlertIntegration, error) {
	items, err := s.repo.ListAlertIntegrations(ctx)
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []model.AlertIntegration{}, nil
	}
	return items, nil
}

// Create generates a server-owned 43-char 256-bit base64url integrationKey and
// 256-bit chai_ secret, persists SHA-256 + optional AAD ciphertext, and returns
// the one-time plaintext secret.
func (s *AlertIntegrationService) Create(ctx context.Context, actor AuthenticatedUser, req model.AlertIntegrationCreateRequest) (model.AlertIntegrationWithSecret, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.AlertIntegrationWithSecret{}, ErrQueryCredentialForbidden
	}
	name, err := model.ValidateAlertDisplayName(req.Name)
	if err != nil {
		return model.AlertIntegrationWithSecret{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	provider, err := model.ValidateAlertProvider(req.Provider)
	if err != nil {
		return model.AlertIntegrationWithSecret{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if req.ExternalSystem != nil {
		extSys, extErr := model.ValidateAlertExternalSystem(*req.ExternalSystem)
		if extErr != nil {
			return model.AlertIntegrationWithSecret{}, fmt.Errorf("%w: %v", ErrValidationFailed, extErr)
		}
		if extSys == "" {
			req.ExternalSystem = nil
		} else {
			req.ExternalSystem = &extSys
		}
	}
	if err := validateOptionalPositiveID("allowedEnvironmentId", req.AllowedEnvironmentID); err != nil {
		return model.AlertIntegrationWithSecret{}, err
	}
	if err := validateOptionalPositiveID("allowedOwnerId", req.AllowedOwnerID); err != nil {
		return model.AlertIntegrationWithSecret{}, err
	}
	if err := validateOptionalPositiveID("defaultEnvironmentId", req.DefaultEnvironmentID); err != nil {
		return model.AlertIntegrationWithSecret{}, err
	}
	if err := validateOptionalPositiveID("defaultTeamId", req.DefaultTeamID); err != nil {
		return model.AlertIntegrationWithSecret{}, err
	}
	maxPrio := model.AlertMaxPriorityP1
	if req.MaxPriority != nil && strings.TrimSpace(*req.MaxPriority) != "" {
		validated, pErr := model.ValidateAlertMaxPriority(*req.MaxPriority)
		if pErr != nil {
			return model.AlertIntegrationWithSecret{}, fmt.Errorf("%w: %v", ErrValidationFailed, pErr)
		}
		maxPrio = validated
	}
	req.Name = name
	req.Provider = provider
	req.MaxPriority = &maxPrio

	key, err := generateIntegrationKey43()
	if err != nil {
		return model.AlertIntegrationWithSecret{}, err
	}
	secret, digest, ciphertext, err := s.generateSecretMaterial(key)
	if err != nil {
		return model.AlertIntegrationWithSecret{}, err
	}

	created, err := s.repo.CreateAlertIntegrationWithAudit(ctx, actor.ID, key, req, digest, ciphertext)
	if err != nil {
		return model.AlertIntegrationWithSecret{}, err
	}
	return model.AlertIntegrationWithSecret{
		Integration: created,
		Secret:      secret,
	}, nil
}

// Update modifies mutable integration fields.
func (s *AlertIntegrationService) Update(ctx context.Context, actor AuthenticatedUser, id uint64, req model.AlertIntegrationUpdateRequest) (model.AlertIntegration, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.AlertIntegration{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.AlertIntegration{}, fmt.Errorf("%w: alert integration id must be positive", ErrValidationFailed)
	}
	if req.Name == nil && req.HMACEnabled == nil && !req.ExternalSystemSet &&
		!req.AllowedEnvironmentIDSet && !req.AllowedOwnerIDSet &&
		!req.DefaultEnvironmentIDSet && !req.DefaultTeamIDSet &&
		req.MaxPriority == nil && req.IsActive == nil {
		return model.AlertIntegration{}, fmt.Errorf("%w: at least one field must be provided", ErrValidationFailed)
	}
	if req.Name != nil {
		name, err := model.ValidateAlertDisplayName(*req.Name)
		if err != nil {
			return model.AlertIntegration{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.Name = &name
	}
	if req.ExternalSystemSet && req.ExternalSystem != nil {
		extSys, err := model.ValidateAlertExternalSystem(*req.ExternalSystem)
		if err != nil {
			return model.AlertIntegration{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		if extSys == "" {
			req.ExternalSystem = nil
		} else {
			req.ExternalSystem = &extSys
		}
	}
	if req.AllowedEnvironmentIDSet {
		if err := validateOptionalPositiveID("allowedEnvironmentId", req.AllowedEnvironmentID); err != nil {
			return model.AlertIntegration{}, err
		}
	}
	if req.AllowedOwnerIDSet {
		if err := validateOptionalPositiveID("allowedOwnerId", req.AllowedOwnerID); err != nil {
			return model.AlertIntegration{}, err
		}
	}
	if req.DefaultEnvironmentIDSet {
		if err := validateOptionalPositiveID("defaultEnvironmentId", req.DefaultEnvironmentID); err != nil {
			return model.AlertIntegration{}, err
		}
	}
	if req.DefaultTeamIDSet {
		if err := validateOptionalPositiveID("defaultTeamId", req.DefaultTeamID); err != nil {
			return model.AlertIntegration{}, err
		}
	}
	if req.MaxPriority != nil {
		mp, err := model.ValidateAlertMaxPriority(*req.MaxPriority)
		if err != nil {
			return model.AlertIntegration{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.MaxPriority = &mp
	}
	return s.repo.UpdateAlertIntegrationWithAudit(ctx, actor.ID, id, req)
}

// Delete removes an unused alert integration.
func (s *AlertIntegrationService) Delete(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if actor.ID == 0 || !isAdmin(actor) {
		return ErrQueryCredentialForbidden
	}
	if id == 0 {
		return fmt.Errorf("%w: alert integration id must be positive", ErrValidationFailed)
	}
	return s.repo.DeleteAlertIntegrationWithAudit(ctx, actor.ID, id)
}

// RotateSecret replaces an integration's secret digest and encrypted ciphertext
// and returns the new one-time plaintext secret.
func (s *AlertIntegrationService) RotateSecret(ctx context.Context, actor AuthenticatedUser, id uint64) (model.AlertIntegrationWithSecret, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.AlertIntegrationWithSecret{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.AlertIntegrationWithSecret{}, fmt.Errorf("%w: alert integration id must be positive", ErrValidationFailed)
	}
	existing, err := s.repo.GetAlertIntegrationByID(ctx, id)
	if err != nil {
		return model.AlertIntegrationWithSecret{}, err
	}
	secret, digest, ciphertext, err := s.generateSecretMaterial(existing.IntegrationKey)
	if err != nil {
		return model.AlertIntegrationWithSecret{}, err
	}
	updated, err := s.repo.RotateAlertIntegrationSecretWithAudit(ctx, actor.ID, id, digest, ciphertext)
	if err != nil {
		return model.AlertIntegrationWithSecret{}, err
	}
	return model.AlertIntegrationWithSecret{
		Integration: updated,
		Secret:      secret,
	}, nil
}

// VerifySecret authenticates an inbound alert webhook strictly by:
//   - Baseline: Authorization: Bearer <chai_secret> compared via subtle.ConstantTimeCompare
//   - Optional HMAC (when rec.HMACEnabled): HMAC-SHA256(secret, timestamp + "." + rawBody)
//     with +/-300s timestamp replay window ([W1-P0-3]).
//
// Always performs subtle.ConstantTimeCompare against fixedDummySHA256 even when
// key is missing/malformed/disabled, collapsing every failure to uniform 401 ([W1-P0-2]).
func (s *AlertIntegrationService) VerifySecret(
	ctx context.Context,
	integrationKey string,
	bearerSecret string,
	timestampHeader string,
	signatureHeader string,
	rawBody []byte,
) (*model.AlertIntegrationRecord, error) {
	rec, _, err := s.verifySecretDetailed(ctx, integrationKey, bearerSecret, timestampHeader, signatureHeader, rawBody)
	return rec, err
}

// verifySecretDetailed runs identical constant-time authentication as VerifySecret
// and additionally reports whether integrationKey matched an existing row so the
// intake rate limiter avoids creating per-random-key buckets on unknown/malformed keys.
func (s *AlertIntegrationService) verifySecretDetailed(
	ctx context.Context,
	integrationKey string,
	bearerSecret string,
	timestampHeader string,
	signatureHeader string,
	rawBody []byte,
) (*model.AlertIntegrationRecord, bool, error) {
	trimmedBearer := strings.TrimSpace(bearerSecret)
	bearerDigest := sha256.Sum256([]byte(trimmedBearer))

	// Reject ControlHub machine credentials immediately (never collide with chmp_).
	if strings.HasPrefix(trimmedBearer, "chmp_") {
		_ = subtle.ConstantTimeCompare(bearerDigest[:], fixedDummySHA256[:])
		return nil, false, ErrAlertIngestUnauthorized
	}

	key, err := model.ValidateAlertIntegrationKey(integrationKey)
	if err != nil {
		_ = subtle.ConstantTimeCompare(bearerDigest[:], fixedDummySHA256[:])
		return nil, false, ErrAlertIngestUnauthorized
	}
	rec, err := s.repo.GetAlertIntegrationByKey(ctx, key)
	if err != nil {
		_ = subtle.ConstantTimeCompare(bearerDigest[:], fixedDummySHA256[:])
		if errors.Is(err, ErrAlertIntegrationNotFound) {
			return nil, false, ErrAlertIngestUnauthorized
		}
		return nil, false, err
	}
	if rec == nil || !rec.IsActive {
		_ = subtle.ConstantTimeCompare(bearerDigest[:], fixedDummySHA256[:])
		return nil, rec != nil, ErrAlertIngestUnauthorized
	}

	if rec.HMACEnabled {
		// When HMAC is required, an optional Authorization: Bearer header (if sent)
		// must also match the integration secret; never ignore a wrong Bearer token.
		if trimmedBearer != "" && subtle.ConstantTimeCompare(bearerDigest[:], rec.SecretSHA256[:]) != 1 {
			return nil, true, ErrAlertIngestUnauthorized
		}
		if s.verifyHMAC(rec, key, timestampHeader, signatureHeader, rawBody) {
			return rec, true, nil
		}
		return nil, true, ErrAlertIngestUnauthorized
	}

	// Baseline Bearer auth (also allows valid HMAC if caller sends timestamp+signature instead).
	if trimmedBearer != "" {
		if subtle.ConstantTimeCompare(bearerDigest[:], rec.SecretSHA256[:]) != 1 {
			return nil, true, ErrAlertIngestUnauthorized
		}
		if strings.TrimSpace(signatureHeader) != "" && !s.verifyHMAC(rec, key, timestampHeader, signatureHeader, rawBody) {
			return nil, true, ErrAlertIngestUnauthorized
		}
		return rec, true, nil
	}
	if strings.TrimSpace(signatureHeader) != "" {
		if s.verifyHMAC(rec, key, timestampHeader, signatureHeader, rawBody) {
			return rec, true, nil
		}
	}
	_ = subtle.ConstantTimeCompare(bearerDigest[:], fixedDummySHA256[:])
	return nil, true, ErrAlertIngestUnauthorized
}

func (s *AlertIntegrationService) verifyHMAC(rec *model.AlertIntegrationRecord, key, timestampHeader, signatureHeader string, rawBody []byte) bool {
	tsStr := strings.TrimSpace(timestampHeader)
	sigStr := strings.TrimSpace(signatureHeader)
	if tsStr == "" || !strings.HasPrefix(sigStr, "sha256=") {
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		return false
	}
	tsUnix, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		return false
	}
	nowUnix := s.clock.Now().UTC().Unix()
	delta := nowUnix - tsUnix
	if delta < 0 {
		delta = -delta
	}
	if delta > model.AlertHMACReplayWindowSeconds {
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		return false
	}
	providedBytes, err := hex.DecodeString(strings.ToLower(strings.TrimPrefix(sigStr, "sha256=")))
	if err != nil || len(providedBytes) != 32 || s.keyring == nil || rec.SecretCiphertext == "" {
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		return false
	}
	plaintext, decErr := s.keyring.Decrypt(alertIntegrationSecretAAD(key), rec.SecretCiphertext)
	if decErr != nil || plaintext == "" {
		_ = subtle.ConstantTimeCompare(fixedDummySHA256[:], fixedDummySHA256[:])
		return false
	}
	mac := hmac.New(sha256.New, []byte(plaintext))
	_, _ = mac.Write([]byte(tsStr))
	_, _ = mac.Write([]byte("."))
	_, _ = mac.Write(rawBody)
	expected := mac.Sum(nil)
	return subtle.ConstantTimeCompare(providedBytes, expected) == 1
}

func generateIntegrationKey43() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate alert integration key: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

func (s *AlertIntegrationService) generateSecretMaterial(integrationKey string) (secret string, digest [32]byte, ciphertext string, err error) {
	var raw [32]byte
	if _, err = rand.Read(raw[:]); err != nil {
		return "", digest, "", fmt.Errorf("generate alert integration secret: %w", err)
	}
	secret = model.AlertIntegrationSecretPrefix + hex.EncodeToString(raw[:])
	digest = sha256.Sum256([]byte(secret))
	if s.keyring != nil {
		ciphertext, _, err = s.keyring.Encrypt(alertIntegrationSecretAAD(integrationKey), secret)
		if err != nil {
			return "", digest, "", fmt.Errorf("encrypt alert integration secret: %w", err)
		}
	}
	return secret, digest, ciphertext, nil
}

// AlertIntegrationSecretAAD returns the domain-separated Vault GCM AAD for alert_integrations secrets.
func AlertIntegrationSecretAAD(integrationKey string) string {
	return "alert-integration-secret:" + integrationKey
}

func alertIntegrationSecretAAD(integrationKey string) string {
	return AlertIntegrationSecretAAD(integrationKey)
}

func validateOptionalPositiveID(field string, v *uint64) error {
	if v != nil && *v == 0 {
		return fmt.Errorf("%w: %s must be a positive integer", ErrValidationFailed, field)
	}
	return nil
}
