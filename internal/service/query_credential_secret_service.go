package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
)

// QueryCredentialSecretRewrapFunc transforms one stored secret record during
// an atomic vault master-key rewrap transaction.
type QueryCredentialSecretRewrapFunc func(rec model.QueryCredentialSecretRecord) (newKeyID, newCiphertext string, rewrapped bool, err error)

// QueryCredentialSecretStore defines durable atomic persistence for managed
// encrypted query target credential secrets and their audit trail.
type QueryCredentialSecretStore interface {
	ListSecretSummaries(ctx context.Context) ([]model.QueryCredentialSecretSummary, error)
	UpsertSecretWithAudit(ctx context.Context, credentialRef, keyID, dsnCiphertext string, actorUserID uint64) (model.QueryCredentialSecretSummary, bool, error)
	DeleteSecretWithAudit(ctx context.Context, credentialRef string, actorUserID uint64) error
	RewrapSecretsWithAudit(ctx context.Context, primaryKeyID string, actorUserID uint64, rewrap QueryCredentialSecretRewrapFunc) (model.QueryCredentialSecretRewrapResult, error)
}

// TargetPoolInvalidator evicts cached target database pools so credential
// rotation or deletion takes effect immediately without restarting the server.
type TargetPoolInvalidator interface {
	InvalidateAll()
}

// QueryCredentialEnvInspector reports whether an env fallback exists for a
// validated credentialRef without exposing any secret value.
type QueryCredentialEnvInspector interface {
	HasEnv(credentialRef string) bool
}

// QueryCredentialSecretService manages AES-256-GCM encrypted target credential
// secrets, immediate pool cache invalidation, and governance webhook emission.
type QueryCredentialSecretService struct {
	store    QueryCredentialSecretStore
	keyring  *credvault.Keyring
	env      QueryCredentialEnvInspector
	pools    TargetPoolInvalidator
	webhooks GovernanceWebhookEmitter
	clock    Clock
}

// NewQueryCredentialSecretService constructs a QueryCredentialSecretService.
func NewQueryCredentialSecretService(
	store QueryCredentialSecretStore,
	keyring *credvault.Keyring,
	env QueryCredentialEnvInspector,
	pools TargetPoolInvalidator,
	clock Clock,
) *QueryCredentialSecretService {
	if clock == nil {
		clock = wallClock{}
	}
	return &QueryCredentialSecretService{
		store:   store,
		keyring: keyring,
		env:     env,
		pools:   pools,
		clock:   clock,
	}
}

// WithWebhookEmitter enables non-blocking governance webhook notifications on
// credential secret creation and rotation.
func (s *QueryCredentialSecretService) WithWebhookEmitter(emitter GovernanceWebhookEmitter) *QueryCredentialSecretService {
	s.webhooks = emitter
	return s
}

// List returns metadata summaries for all managed query credential secrets,
// annotated with whether an env-var fallback is also configured. Never returns
// DSN, password, or ciphertext bytes.
func (s *QueryCredentialSecretService) List(ctx context.Context) ([]model.QueryCredentialSecretSummary, error) {
	items, err := s.store.ListSecretSummaries(ctx)
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []model.QueryCredentialSecretSummary{}, nil
	}
	for i := range items {
		items[i].HasEnvFallback = s.env != nil && s.env.HasEnv(items[i].CredentialRef)
	}
	return items, nil
}

// Upsert validates the admin actor, ref, and write-only DSN, seals the DSN with
// AAD-bound AES-256-GCM, atomically persists and audits the change, invalidates
// all cached target connection pools, and emits a sanitized credential.rotated
// governance webhook event.
func (s *QueryCredentialSecretService) Upsert(
	ctx context.Context,
	actor AuthenticatedUser,
	credentialRef string,
	input model.QueryCredentialSecretUpsertInput,
) (model.QueryCredentialSecretSummary, bool, error) {
	if !isAdmin(actor) || actor.ID == 0 {
		return model.QueryCredentialSecretSummary{}, false, ErrQueryCredentialForbidden
	}
	if err := model.ValidateCredentialRef(credentialRef); err != nil {
		return model.QueryCredentialSecretSummary{}, false, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if err := model.ValidateQueryCredentialSecretDSN(input.DSN); err != nil {
		return model.QueryCredentialSecretSummary{}, false, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if s.keyring == nil {
		return model.QueryCredentialSecretSummary{}, false, errors.New("credential vault keyring is not configured")
	}

	ciphertext, keyID, err := s.keyring.Encrypt(credentialRef, input.DSN)
	if err != nil {
		return model.QueryCredentialSecretSummary{}, false, errors.New("failed to encrypt managed credential secret")
	}

	summary, created, err := s.store.UpsertSecretWithAudit(ctx, credentialRef, keyID, ciphertext, actor.ID)
	if err != nil {
		return model.QueryCredentialSecretSummary{}, false, err
	}
	summary.HasEnvFallback = s.env != nil && s.env.HasEnv(credentialRef)

	if s.pools != nil {
		s.pools.InvalidateAll()
	}

	if s.webhooks != nil {
		action := "rotated"
		if created {
			action = "created"
		}
		actorID := actor.ID
		s.webhooks.Emit(model.GovernanceWebhookEvent{
			EventType:   model.GovernanceWebhookEventCredentialRotated,
			OccurredAt:  s.now().UTC(),
			ActorUserID: &actorID,
			Summary: map[string]any{
				"credentialRef": summary.CredentialRef,
				"action":        action,
				"keyId":         summary.KeyID,
			},
		})
	}

	return summary, created, nil
}

// Delete enforces the admin boundary, validates credentialRef, atomically
// removes the managed secret with audit, and invalidates cached target pools.
func (s *QueryCredentialSecretService) Delete(ctx context.Context, actor AuthenticatedUser, credentialRef string) error {
	if !isAdmin(actor) || actor.ID == 0 {
		return ErrQueryCredentialForbidden
	}
	if err := model.ValidateCredentialRef(credentialRef); err != nil {
		return fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if err := s.store.DeleteSecretWithAudit(ctx, credentialRef, actor.ID); err != nil {
		return err
	}
	if s.pools != nil {
		s.pools.InvalidateAll()
	}
	return nil
}

// RewrapAll re-encrypts every managed query credential secret sealed under a
// non-primary key using the active primary vault key, updating rows and
// recording a counts-only query.credential.vault_rewrapped audit event atomically.
func (s *QueryCredentialSecretService) RewrapAll(
	ctx context.Context,
	actor AuthenticatedUser,
) (model.QueryCredentialSecretRewrapResult, error) {
	if !isAdmin(actor) || actor.ID == 0 {
		return model.QueryCredentialSecretRewrapResult{}, ErrQueryCredentialForbidden
	}
	if s.keyring == nil {
		return model.QueryCredentialSecretRewrapResult{}, errors.New("credential vault keyring is not configured")
	}
	primaryKeyID := s.keyring.PrimaryKeyID()
	return s.store.RewrapSecretsWithAudit(ctx, primaryKeyID, actor.ID, func(rec model.QueryCredentialSecretRecord) (string, string, bool, error) {
		newCT, rewrapped, err := s.keyring.Rewrap(rec.CredentialRef, rec.DSNCiphertext)
		if err != nil {
			return "", "", false, fmt.Errorf("rewrap managed credential secret %q: failed to decrypt or re-encrypt", rec.CredentialRef)
		}
		if !rewrapped && rec.KeyID == primaryKeyID {
			return primaryKeyID, rec.DSNCiphertext, false, nil
		}
		return primaryKeyID, newCT, true, nil
	})
}

func (s *QueryCredentialSecretService) now() time.Time {
	if s.clock != nil {
		return s.clock.Now()
	}
	return time.Now()
}
