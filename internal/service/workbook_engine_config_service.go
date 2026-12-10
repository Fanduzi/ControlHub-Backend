package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

var (
	// ErrConflict indicates a concurrent write conflict (HTTP 409).
	ErrConflict = errors.New("conflict")
	// ErrWorkbookEngineConfigNotFound indicates no DB-managed workbook engine
	// config exists for the requested resource ID.
	ErrWorkbookEngineConfigNotFound = errors.New("workbook engine config not found")
	// ErrWorkbookEngineConfigForbidden indicates a non-admin actor attempted to
	// access or modify DB-managed workbook engine configurations.
	ErrWorkbookEngineConfigForbidden = errors.New("workbook engine configuration requires admin role")
)

// WorkbookEngineManagedStore reads ALL DB-managed workbook engine configs for
// one engine (including disabled/archived rows) so engines enforce revocation
// overrides and fail closed on lookup errors without falling back to files.
type WorkbookEngineManagedStore interface {
	ListWorkbookEngineConfigsByEngine(ctx context.Context, engine model.WorkbookEngineType) ([]model.WorkbookEngineConfig, error)
}

// WorkbookEngineConfigStore defines atomic persistence for DB-managed workbook
// engine configs and their audit events.
type WorkbookEngineConfigStore interface {
	ListWorkbookEngineConfigs(ctx context.Context) ([]model.WorkbookEngineConfig, error)
	GetWorkbookEngineConfig(ctx context.Context, resourceID uint64) (model.WorkbookEngineConfig, error)
	UpsertWorkbookEngineConfigWithAudit(ctx context.Context, rec model.WorkbookEngineConfig, actorUserID uint64) (model.WorkbookEngineConfig, bool, error)
	DeleteWorkbookEngineConfigWithAudit(ctx context.Context, resourceID uint64, actorUserID uint64) error
}

// WorkbookEngineResourceReader verifies the target inventory resource before
// saving a DB-managed workbook engine configuration.
type WorkbookEngineResourceReader interface {
	GetResourceContext(ctx context.Context, id uint64) (*model.Resource, error)
}

// WorkbookEngineConfigService governs admin-only CRUD for DB-managed ClickHouse,
// Redis, and MongoDB workbook configurations, enriches responses with Vault
// secretSource metadata, and invalidates cached target pools on mutations.
type WorkbookEngineConfigService struct {
	store     WorkbookEngineConfigStore
	resources WorkbookEngineResourceReader
	resolver  QueryCredentialResolver
	pools     TargetPoolInvalidator
	webhooks  GovernanceWebhookEmitter
}

// WithWebhookEmitter attaches a non-blocking governance webhook dispatcher for
// sanitized workbook_engine.updated notifications (IDs and enums only).
func (s *WorkbookEngineConfigService) WithWebhookEmitter(emitter GovernanceWebhookEmitter) *WorkbookEngineConfigService {
	if s != nil {
		s.webhooks = emitter
	}
	return s
}

// NewWorkbookEngineConfigService wires the DB store, resource reader, credential
// resolver (for secretSource inspection), and pool invalidator.
func NewWorkbookEngineConfigService(
	store WorkbookEngineConfigStore,
	resources WorkbookEngineResourceReader,
	resolver QueryCredentialResolver,
	pools TargetPoolInvalidator,
) *WorkbookEngineConfigService {
	return &WorkbookEngineConfigService{
		store:     store,
		resources: resources,
		resolver:  resolver,
		pools:     pools,
	}
}

// List returns all DB-managed workbook engine configurations enriched with
// secretSource and resource metadata (never returning secrets).
func (s *WorkbookEngineConfigService) List(ctx context.Context) ([]model.WorkbookEngineConfigSummary, error) {
	rows, err := s.store.ListWorkbookEngineConfigs(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]model.WorkbookEngineConfigSummary, 0, len(rows))
	for _, row := range rows {
		items = append(items, s.toSummary(ctx, row))
	}
	return items, nil
}

// Get returns one DB-managed workbook engine configuration enriched with
// secretSource and resource metadata.
func (s *WorkbookEngineConfigService) Get(ctx context.Context, resourceID uint64) (model.WorkbookEngineConfigSummary, error) {
	if resourceID == 0 {
		return model.WorkbookEngineConfigSummary{}, fmt.Errorf("%w: resourceId must be a positive integer", ErrValidationFailed)
	}
	row, err := s.store.GetWorkbookEngineConfig(ctx, resourceID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrWorkbookEngineConfigNotFound) {
			return model.WorkbookEngineConfigSummary{}, ErrWorkbookEngineConfigNotFound
		}
		return model.WorkbookEngineConfigSummary{}, err
	}
	return s.toSummary(ctx, row), nil
}

// Upsert validates the admin actor, target resource eligibility (exists, active,
// database_instance, matching resource_subtype), and strict engine config JSON,
// then atomically persists and audits the config and invalidates cached pools.
func (s *WorkbookEngineConfigService) Upsert(
	ctx context.Context,
	actor AuthenticatedUser,
	resourceID uint64,
	input model.WorkbookEngineConfigUpsertInput,
) (model.WorkbookEngineConfigSummary, bool, error) {
	if !isAdmin(actor) || actor.ID == 0 {
		return model.WorkbookEngineConfigSummary{}, false, ErrWorkbookEngineConfigForbidden
	}
	if resourceID == 0 {
		return model.WorkbookEngineConfigSummary{}, false, fmt.Errorf("%w: resourceId must be a positive integer", ErrValidationFailed)
	}
	canonicalConfig, err := input.ValidateAndNormalize()
	if err != nil {
		return model.WorkbookEngineConfigSummary{}, false, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if s.resources == nil {
		return model.WorkbookEngineConfigSummary{}, false, errors.New("workbook engine resource reader is not configured")
	}
	res, err := s.resources.GetResourceContext(ctx, resourceID)
	if err != nil {
		if errors.Is(err, ErrResourceNotFound) || errors.Is(err, sql.ErrNoRows) {
			return model.WorkbookEngineConfigSummary{}, false, ErrResourceNotFound
		}
		return model.WorkbookEngineConfigSummary{}, false, err
	}
	if res == nil {
		return model.WorkbookEngineConfigSummary{}, false, ErrResourceNotFound
	}
	if res.IsArchived() {
		return model.WorkbookEngineConfigSummary{}, false, ErrResourceArchived
	}
	if res.ResourceType != model.ResourceTypeDatabaseInstance {
		return model.WorkbookEngineConfigSummary{}, false, fmt.Errorf("%w: target resource must be a database_instance", ErrValidationFailed)
	}
	subtype := strings.ToLower(strings.TrimSpace(res.ResourceSubtype))
	if subtype != string(input.Engine) {
		return model.WorkbookEngineConfigSummary{}, false, fmt.Errorf("%w: target resource subtype does not match engine %s", ErrValidationFailed, input.Engine)
	}

	rec := model.WorkbookEngineConfig{
		ResourceID:        resourceID,
		Engine:            input.Engine,
		CredentialRef:     input.CredentialRef,
		EnvironmentPolicy: input.EnvironmentPolicy,
		Enabled:           input.Enabled,
		Config:            canonicalConfig,
	}
	saved, created, err := s.store.UpsertWorkbookEngineConfigWithAudit(ctx, rec, actor.ID)
	if err != nil {
		return model.WorkbookEngineConfigSummary{}, false, err
	}
	if s.pools != nil {
		s.pools.InvalidateAll()
	}
	if s.webhooks != nil {
		action := "updated"
		if created {
			action = "created"
		}
		actorID := actor.ID
		targetID := saved.ResourceID
		s.webhooks.Emit(model.GovernanceWebhookEvent{
			EventType:        model.WebhookEventWorkbookEngineUpdated,
			ActorUserID:      &actorID,
			TargetResourceID: &targetID,
			Summary: map[string]any{
				"action":            action,
				"resourceId":        saved.ResourceID,
				"engine":            string(saved.Engine),
				"environmentPolicy": string(saved.EnvironmentPolicy),
				"enabled":           saved.Enabled,
				"version":           saved.Version,
			},
		})
	}
	return s.toSummary(ctx, saved), created, nil
}

// Delete enforces the admin boundary, atomically deletes the DB-managed config
// with audit, and invalidates cached target pools so removal takes effect immediately.
func (s *WorkbookEngineConfigService) Delete(ctx context.Context, actor AuthenticatedUser, resourceID uint64) error {
	if !isAdmin(actor) || actor.ID == 0 {
		return ErrWorkbookEngineConfigForbidden
	}
	if resourceID == 0 {
		return fmt.Errorf("%w: resourceId must be a positive integer", ErrValidationFailed)
	}
	if err := s.store.DeleteWorkbookEngineConfigWithAudit(ctx, resourceID, actor.ID); err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrWorkbookEngineConfigNotFound) {
			return ErrWorkbookEngineConfigNotFound
		}
		return err
	}
	if s.pools != nil {
		s.pools.InvalidateAll()
	}
	if s.webhooks != nil {
		actorID := actor.ID
		targetID := resourceID
		s.webhooks.Emit(model.GovernanceWebhookEvent{
			EventType:        model.WebhookEventWorkbookEngineUpdated,
			ActorUserID:      &actorID,
			TargetResourceID: &targetID,
			Summary: map[string]any{
				"action":     "deleted",
				"resourceId": resourceID,
			},
		})
	}
	return nil
}

func (s *WorkbookEngineConfigService) toSummary(ctx context.Context, rec model.WorkbookEngineConfig) model.WorkbookEngineConfigSummary {
	secretSource := model.QueryCredentialSecretSourceUnconfigured
	if inspector, ok := s.resolver.(QueryCredentialSecretSourceInspector); ok && rec.CredentialRef != "" {
		secretSource = inspector.InspectSecretSource(ctx, rec.CredentialRef)
	}
	return model.WorkbookEngineConfigSummary{
		ResourceID:        rec.ResourceID,
		ResourceName:      rec.ResourceName,
		EnvironmentSlug:   rec.EnvironmentSlug,
		Engine:            rec.Engine,
		CredentialRef:     rec.CredentialRef,
		EnvironmentPolicy: rec.EnvironmentPolicy,
		Enabled:           rec.Enabled,
		Version:           rec.Version,
		SecretSource:      secretSource,
		Config:            rec.Config,
		UpdatedByUserID:   rec.UpdatedByUserID,
		CreatedAt:         rec.CreatedAt,
		UpdatedAt:         rec.UpdatedAt,
	}
}
