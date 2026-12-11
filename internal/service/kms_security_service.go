package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
)

// ErrKMSUnavailable indicates the external KMS provider failed a health check
// or self-test (mapped to HTTP 503 kms_unavailable).
var ErrKMSUnavailable = errors.New("kms provider unavailable")

// VaultSecurityStore defines the MySQL persistence operations required by
// KMSSecurityService for 7-table inventory inspection, self-test auditing, and
// lock-free CAS rewrap across all Vault-sealed secret tables.
type VaultSecurityStore interface {
	InspectVaultInventory(ctx context.Context, envelopeVersion, primaryKeyID string) ([]model.VaultTableSecretInventory, error)
	RecordKMSSelfTestAudit(ctx context.Context, actorUserID uint64, status credvault.KMSHealthStatus) error
	RewrapAllVaultTables(ctx context.Context, keyring *credvault.Keyring, legacyJWTSecret string, actorUserID uint64) (model.UnifiedVaultRewrapResult, error)
}

// KMSSecurityService exposes fresh global admin operations for inspecting KMS
// status across all 7 secret tables, running non-mutating wrap/unwrap self-tests,
// and running unified lock-free CAS 7-table vault rewraps.
type KMSSecurityService struct {
	store           VaultSecurityStore
	keyring         *credvault.Keyring
	legacyJWTSecret string
	clock           Clock
}

// NewKMSSecurityService constructs a KMSSecurityService.
func NewKMSSecurityService(store VaultSecurityStore, keyring *credvault.Keyring, legacyJWTSecret string, clock Clock) *KMSSecurityService {
	if clock == nil {
		clock = wallClock{}
	}
	return &KMSSecurityService{
		store:           store,
		keyring:         keyring,
		legacyJWTSecret: legacyJWTSecret,
		clock:           clock,
	}
}

func requireGlobalAdminActor(actor AuthenticatedUser) error {
	if actor.ID == 0 || !isAdmin(actor) || actor.AccessMode == model.AccessModeScoped || !actor.AccessScope.Unrestricted || actor.AccessScope.IsRestricted() {
		return ErrQueryCredentialForbidden
	}
	return nil
}

// Status returns active KMS provider metadata, live non-mutating health check
// results, and encryption key hygiene counts across all 7 secret tables.
func (s *KMSSecurityService) Status(ctx context.Context, actor AuthenticatedUser) (model.KMSStatusResponse, error) {
	if err := requireGlobalAdminActor(actor); err != nil {
		return model.KMSStatusResponse{}, err
	}
	if s.keyring == nil {
		return model.KMSStatusResponse{}, errors.New("credential vault keyring is not configured")
	}

	healthCtx, cancel := context.WithTimeout(ctx, credvault.DefaultKMSTimeout)
	defer cancel()
	health, _ := s.keyring.CheckHealth(healthCtx)

	tables, err := s.store.InspectVaultInventory(ctx, s.keyring.ActiveEnvelopeVersion(), s.keyring.PrimaryKeyID())
	if err != nil {
		return model.KMSStatusResponse{}, err
	}
	if tables == nil {
		tables = []model.VaultTableSecretInventory{}
	}
	var totalSecrets, totalLegacy int64
	for _, t := range tables {
		totalSecrets += t.TotalCount
		totalLegacy += t.LegacyCount
	}

	return model.KMSStatusResponse{
		Provider:              s.keyring.ProviderName(),
		LegacyProvider:        s.keyring.LegacyProviderName(),
		ActiveEnvelopeVersion: s.keyring.ActiveEnvelopeVersion(),
		PrimaryKeyID:          s.keyring.PrimaryKeyID(),
		DerivedFallback:       s.keyring.IsDerivedFallback(),
		LocalLegacyKeyCount:   s.keyring.LocalLegacyKeyCount(),
		UnwrapCacheTTLSeconds: int(s.keyring.UnwrapCacheTTL() / time.Second),
		Healthy:               health.Healthy,
		KeyVersion:            health.KeyVersion,
		KeyState:              health.KeyState,
		HealthLatencyMs:       health.LatencyMs,
		HealthMessage:         health.Message,
		CheckedAt:             s.now().UTC(),
		Tables:                tables,
		TotalSecrets:          totalSecrets,
		TotalLegacySecrets:    totalLegacy,
	}, nil
}

// SelfTest runs an ephemeral 32-byte random-DEK wrap/unwrap round-trip without
// mutating any database secret rows, records a security.kms.self_test audit
// event, and returns ErrKMSUnavailable when the provider fails.
func (s *KMSSecurityService) SelfTest(ctx context.Context, actor AuthenticatedUser) (model.KMSSelfTestResponse, error) {
	if err := requireGlobalAdminActor(actor); err != nil {
		return model.KMSSelfTestResponse{}, err
	}
	if s.keyring == nil {
		return model.KMSSelfTestResponse{}, errors.New("credential vault keyring is not configured")
	}

	testCtx, cancel := context.WithTimeout(ctx, 2*credvault.DefaultKMSTimeout)
	defer cancel()
	status, testErr := s.keyring.SelfTest(testCtx)
	if s.store != nil {
		if auditErr := s.store.RecordKMSSelfTestAudit(ctx, actor.ID, status); auditErr != nil {
			return model.KMSSelfTestResponse{}, fmt.Errorf("record kms self-test audit: %w", auditErr)
		}
	}
	resp := model.KMSSelfTestResponse{
		Provider:  status.Provider,
		KeyID:     status.KeyID,
		Passed:    status.Healthy && testErr == nil,
		LatencyMs: status.LatencyMs,
		Message:   status.Message,
		TestedAt:  s.now().UTC(),
	}
	if testErr != nil || !status.Healthy {
		return resp, fmt.Errorf("%w: %s", ErrKMSUnavailable, status.Message)
	}
	return resp, nil
}

// RewrapAll performs lock-free CAS re-encryption across all 7 Vault-sealed
// secret tables and returns per-table and aggregate counts.
func (s *KMSSecurityService) RewrapAll(ctx context.Context, actor AuthenticatedUser) (model.UnifiedVaultRewrapResult, error) {
	if err := requireGlobalAdminActor(actor); err != nil {
		return model.UnifiedVaultRewrapResult{}, err
	}
	if s.keyring == nil {
		return model.UnifiedVaultRewrapResult{}, errors.New("credential vault keyring is not configured")
	}
	return s.store.RewrapAllVaultTables(ctx, s.keyring, s.legacyJWTSecret, actor.ID)
}

func (s *KMSSecurityService) now() time.Time {
	if s.clock != nil {
		return s.clock.Now()
	}
	return time.Now()
}
