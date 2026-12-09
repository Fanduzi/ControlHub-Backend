package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/webhook"
)

const (
	maxWebhookNameLen   = 120
	minWebhookSecretLen = 16
	maxWebhookSecretLen = 256
)

var (
	// ErrWebhookNotFound indicates the requested webhook ID does not exist.
	ErrWebhookNotFound = errors.New("governance webhook not found")
	// ErrWebhookURLForbidden indicates the webhook destination violates SSRF policy.
	ErrWebhookURLForbidden = errors.New("governance webhook url is forbidden by SSRF policy")
)

// GovernanceWebhookEmitter is the narrow non-blocking event emission interface
// consumed by governance services (access requests, active query kill, user admin).
type GovernanceWebhookEmitter interface {
	Emit(ev model.GovernanceWebhookEvent)
}

// WebhookUpdatePatch holds validated fields to update on a governance webhook.
type WebhookUpdatePatch struct {
	Name                    *string
	URL                     *string
	SigningSecretCiphertext *string
	EventTypes              *[]string
	IsActive                *bool
}

// WebhookRepository defines durable CRUD persistence for governed webhooks.
type WebhookRepository interface {
	ListWebhooks(ctx context.Context) ([]model.GovernanceWebhook, error)
	GetWebhookByID(ctx context.Context, id uint64) (*model.GovernanceWebhookRecord, error)
	CreateWebhookWithAudit(
		ctx context.Context,
		actorUserID uint64,
		name, url, signingSecretCiphertext string,
		eventTypes []string,
		isActive bool,
		changes []model.AuditChange,
	) (model.GovernanceWebhook, error)
	UpdateWebhookWithAudit(
		ctx context.Context,
		actorUserID uint64,
		id uint64,
		patch WebhookUpdatePatch,
		changes []model.AuditChange,
	) (model.GovernanceWebhook, error)
	DeleteWebhookWithAudit(ctx context.Context, actorUserID uint64, id uint64, changes []model.AuditChange) error
}

// WebhookTestDeliverer sends one synchronous test ping to a webhook target.
type WebhookTestDeliverer interface {
	DeliverTest(ctx context.Context, webhookID uint64, targetURL, signingSecret string, actorUserID uint64) model.GovernanceWebhookTestResult
}

// WebhookService manages admin-configured governed outbound webhooks.
type WebhookService struct {
	repo         WebhookRepository
	cipher       *webhook.SecretCipher
	deliverer    WebhookTestDeliverer
	allowPrivate bool
}

// NewWebhookService constructs a WebhookService.
func NewWebhookService(repo WebhookRepository, cipher *webhook.SecretCipher, deliverer WebhookTestDeliverer, allowPrivate bool) *WebhookService {
	return &WebhookService{
		repo:         repo,
		cipher:       cipher,
		deliverer:    deliverer,
		allowPrivate: allowPrivate,
	}
}

func (s *WebhookService) List(ctx context.Context) ([]model.GovernanceWebhook, error) {
	items, err := s.repo.ListWebhooks(ctx)
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []model.GovernanceWebhook{}, nil
	}
	return items, nil
}

func (s *WebhookService) Create(ctx context.Context, actor AuthenticatedUser, input model.GovernanceWebhookCreateInput) (model.GovernanceWebhook, error) {
	if actor.ID == 0 {
		return model.GovernanceWebhook{}, fmt.Errorf("%w: verified operator actor is required", ErrValidationFailed)
	}
	name, err := validateWebhookName(input.Name)
	if err != nil {
		return model.GovernanceWebhook{}, err
	}
	normalizedURL, err := validateWebhookURL(input.URL, s.allowPrivate)
	if err != nil {
		return model.GovernanceWebhook{}, err
	}
	secret, err := validateWebhookSecret(input.SigningSecret)
	if err != nil {
		return model.GovernanceWebhook{}, err
	}
	events, err := validateWebhookEvents(input.EventTypes)
	if err != nil {
		return model.GovernanceWebhook{}, err
	}
	isActive := true
	if input.IsActive != nil {
		isActive = *input.IsActive
	}

	ciphertext, err := s.cipher.Encrypt(secret)
	if err != nil {
		return model.GovernanceWebhook{}, fmt.Errorf("encrypt webhook secret: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "name", Operation: model.AuditChangeAdd, After: name},
		{Field: "url", Operation: model.AuditChangeAdd, After: normalizedURL},
		{Field: "eventTypes", Operation: model.AuditChangeAdd, After: events},
		{Field: "isActive", Operation: model.AuditChangeAdd, After: isActive},
	}
	return s.repo.CreateWebhookWithAudit(ctx, actor.ID, name, normalizedURL, ciphertext, events, isActive, changes)
}

func (s *WebhookService) Update(ctx context.Context, actor AuthenticatedUser, id uint64, input model.GovernanceWebhookUpdateInput) (model.GovernanceWebhook, error) {
	if actor.ID == 0 || id == 0 {
		return model.GovernanceWebhook{}, fmt.Errorf("%w: valid webhook id and actor are required", ErrValidationFailed)
	}
	if input.Name == nil && input.URL == nil && input.SigningSecret == nil && input.EventTypes == nil && input.IsActive == nil {
		return model.GovernanceWebhook{}, fmt.Errorf("%w: at least one field must be provided", ErrValidationFailed)
	}

	existing, err := s.repo.GetWebhookByID(ctx, id)
	if err != nil {
		return model.GovernanceWebhook{}, err
	}

	var patch WebhookUpdatePatch
	var changes []model.AuditChange

	if input.Name != nil {
		name, err := validateWebhookName(*input.Name)
		if err != nil {
			return model.GovernanceWebhook{}, err
		}
		patch.Name = &name
		if name != existing.Name {
			changes = append(changes, model.AuditChange{Field: "name", Operation: model.AuditChangeUpdate, Before: existing.Name, After: name})
		}
	}
	if input.URL != nil {
		u, err := validateWebhookURL(*input.URL, s.allowPrivate)
		if err != nil {
			return model.GovernanceWebhook{}, err
		}
		patch.URL = &u
		if u != existing.URL {
			changes = append(changes, model.AuditChange{Field: "url", Operation: model.AuditChangeUpdate, Before: existing.URL, After: u})
		}
	}
	if input.SigningSecret != nil {
		secret, err := validateWebhookSecret(*input.SigningSecret)
		if err != nil {
			return model.GovernanceWebhook{}, err
		}
		ct, err := s.cipher.Encrypt(secret)
		if err != nil {
			return model.GovernanceWebhook{}, fmt.Errorf("encrypt rotated webhook secret: %w", err)
		}
		patch.SigningSecretCiphertext = &ct
		changes = append(changes, model.AuditChange{Field: "signingSecretRotated", Operation: model.AuditChangeUpdate, After: true})
	}
	if input.EventTypes != nil {
		events, err := validateWebhookEvents(*input.EventTypes)
		if err != nil {
			return model.GovernanceWebhook{}, err
		}
		patch.EventTypes = &events
		changes = append(changes, model.AuditChange{Field: "eventTypes", Operation: model.AuditChangeUpdate, Before: existing.EventTypes, After: events})
	}
	if input.IsActive != nil {
		active := *input.IsActive
		patch.IsActive = &active
		if active != existing.IsActive {
			changes = append(changes, model.AuditChange{Field: "isActive", Operation: model.AuditChangeUpdate, Before: existing.IsActive, After: active})
		}
	}

	return s.repo.UpdateWebhookWithAudit(ctx, actor.ID, id, patch, changes)
}

func (s *WebhookService) Delete(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if actor.ID == 0 || id == 0 {
		return fmt.Errorf("%w: valid webhook id and actor are required", ErrValidationFailed)
	}
	existing, err := s.repo.GetWebhookByID(ctx, id)
	if err != nil {
		return err
	}
	changes := []model.AuditChange{
		{Field: "name", Operation: model.AuditChangeRemove, Before: existing.Name},
		{Field: "url", Operation: model.AuditChangeRemove, Before: existing.URL},
	}
	return s.repo.DeleteWebhookWithAudit(ctx, actor.ID, id, changes)
}

func (s *WebhookService) TestPing(ctx context.Context, actor AuthenticatedUser, id uint64) (model.GovernanceWebhookTestResult, error) {
	if actor.ID == 0 || id == 0 {
		return model.GovernanceWebhookTestResult{}, fmt.Errorf("%w: valid webhook id and actor are required", ErrValidationFailed)
	}
	rec, err := s.repo.GetWebhookByID(ctx, id)
	if err != nil {
		return model.GovernanceWebhookTestResult{}, err
	}
	secret, err := s.cipher.Decrypt(rec.SigningSecretCiphertext)
	if err != nil {
		return model.GovernanceWebhookTestResult{}, fmt.Errorf("decrypt webhook signing secret: %w", err)
	}
	if s.deliverer == nil {
		return model.GovernanceWebhookTestResult{
			Delivered: false,
			ErrorCode: "dispatcher_unavailable",
		}, nil
	}
	return s.deliverer.DeliverTest(ctx, rec.ID, rec.URL, secret, actor.ID), nil
}

func validateWebhookName(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("%w: name must be valid UTF-8", ErrValidationFailed)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || utf8.RuneCountInString(trimmed) > maxWebhookNameLen {
		return "", fmt.Errorf("%w: name must be between 1 and %d characters", ErrValidationFailed, maxWebhookNameLen)
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%w: name must not contain control characters", ErrValidationFailed)
		}
	}
	return trimmed, nil
}

func validateWebhookURL(raw string, allowPrivate bool) (string, error) {
	normalized, err := webhook.ValidateURL(raw, allowPrivate)
	if err != nil {
		if errors.Is(err, webhook.ErrURLForbidden) {
			return "", fmt.Errorf("%w: %s", ErrWebhookURLForbidden, err.Error())
		}
		return "", fmt.Errorf("%w: %s", ErrValidationFailed, err.Error())
	}
	return normalized, nil
}

func validateWebhookSecret(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("%w: signingSecret must be valid UTF-8", ErrValidationFailed)
	}
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < minWebhookSecretLen || len(trimmed) > maxWebhookSecretLen {
		return "", fmt.Errorf("%w: signingSecret must be between %d and %d bytes", ErrValidationFailed, minWebhookSecretLen, maxWebhookSecretLen)
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%w: signingSecret must not contain control characters", ErrValidationFailed)
		}
	}
	return trimmed, nil
}

func validateWebhookEvents(raw []string) ([]string, error) {
	dedup := model.DedupStrings(raw)
	if len(dedup) == 0 {
		return nil, fmt.Errorf("%w: at least one supported eventType is required", ErrValidationFailed)
	}
	for _, ev := range dedup {
		if !model.IsSupportedGovernanceWebhookEvent(ev) {
			return nil, fmt.Errorf("%w: unsupported webhook eventType %q", ErrValidationFailed, ev)
		}
	}
	return dedup, nil
}
