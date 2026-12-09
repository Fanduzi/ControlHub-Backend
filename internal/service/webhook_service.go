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
	maxWebhookNameLen       = 120
	minWebhookSecretLen     = 16
	maxWebhookSecretLen     = 256
	defaultDeliveryLimit    = 50
	maxWebhookDeliveryLimit = 100
)

var (
	// ErrWebhookNotFound indicates the requested webhook ID does not exist.
	ErrWebhookNotFound = errors.New("governance webhook not found")
	// ErrWebhookDeliveryNotFound indicates the requested delivery ID does not exist for the webhook.
	ErrWebhookDeliveryNotFound = errors.New("governance webhook delivery not found")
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
	PayloadFormat           *string
	IsActive                *bool
}

// WebhookRepository defines durable CRUD persistence for governed webhooks and
// their delivery history.
type WebhookRepository interface {
	ListWebhooks(ctx context.Context) ([]model.GovernanceWebhook, error)
	GetWebhookByID(ctx context.Context, id uint64) (*model.GovernanceWebhookRecord, error)
	CreateWebhookWithAudit(
		ctx context.Context,
		actorUserID uint64,
		name, url, signingSecretCiphertext string,
		eventTypes []string,
		payloadFormat string,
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
	ListDeliveries(ctx context.Context, webhookID uint64, limit int) ([]model.GovernanceWebhookDelivery, error)
	GetDeliveryByID(ctx context.Context, webhookID, deliveryID uint64) (*model.GovernanceWebhookDelivery, error)
	RecordReplayDeliveryWithAudit(
		ctx context.Context,
		actorUserID uint64,
		rec webhook.DeliveryRecordInput,
		changes []model.AuditChange,
	) (model.GovernanceWebhookDelivery, error)
}

// WebhookTestDeliverer sends synchronous test pings and manual replays to a
// webhook target through the shared SSRF-guarded HTTP client.
type WebhookTestDeliverer interface {
	DeliverTest(ctx context.Context, webhookID uint64, targetURL, signingSecret, payloadFormat string, actorUserID uint64) model.GovernanceWebhookTestResult
	SendReplay(ctx context.Context, targetURL, signingSecret, eventType string, payloadJSON []byte) webhook.ReplaySendOutcome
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
	payloadFormat := model.WebhookPayloadFormatControlHub
	if input.PayloadFormat != nil {
		pf, err := validateWebhookPayloadFormat(*input.PayloadFormat)
		if err != nil {
			return model.GovernanceWebhook{}, err
		}
		payloadFormat = pf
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
		{Field: "payloadFormat", Operation: model.AuditChangeAdd, After: payloadFormat},
		{Field: "isActive", Operation: model.AuditChangeAdd, After: isActive},
	}
	return s.repo.CreateWebhookWithAudit(ctx, actor.ID, name, normalizedURL, ciphertext, events, payloadFormat, isActive, changes)
}

func (s *WebhookService) Update(ctx context.Context, actor AuthenticatedUser, id uint64, input model.GovernanceWebhookUpdateInput) (model.GovernanceWebhook, error) {
	if actor.ID == 0 || id == 0 {
		return model.GovernanceWebhook{}, fmt.Errorf("%w: valid webhook id and actor are required", ErrValidationFailed)
	}
	if input.Name == nil && input.URL == nil && input.SigningSecret == nil && input.EventTypes == nil && input.PayloadFormat == nil && input.IsActive == nil {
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
	if input.PayloadFormat != nil {
		pf, err := validateWebhookPayloadFormat(*input.PayloadFormat)
		if err != nil {
			return model.GovernanceWebhook{}, err
		}
		patch.PayloadFormat = &pf
		if pf != existing.PayloadFormat {
			changes = append(changes, model.AuditChange{Field: "payloadFormat", Operation: model.AuditChangeUpdate, Before: existing.PayloadFormat, After: pf})
		}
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
	return s.deliverer.DeliverTest(ctx, rec.ID, rec.URL, secret, rec.PayloadFormat, actor.ID), nil
}

// ListDeliveries returns recent delivery outcomes for one governance webhook.
func (s *WebhookService) ListDeliveries(ctx context.Context, webhookID uint64, limit int) ([]model.GovernanceWebhookDelivery, error) {
	if webhookID == 0 {
		return nil, fmt.Errorf("%w: valid webhook id is required", ErrValidationFailed)
	}
	if limit == 0 {
		limit = defaultDeliveryLimit
	}
	if limit < 1 || limit > maxWebhookDeliveryLimit {
		return nil, fmt.Errorf("%w: limit must be between 1 and %d", ErrValidationFailed, maxWebhookDeliveryLimit)
	}
	if _, err := s.repo.GetWebhookByID(ctx, webhookID); err != nil {
		return nil, err
	}
	items, err := s.repo.ListDeliveries(ctx, webhookID, limit)
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []model.GovernanceWebhookDelivery{}, nil
	}
	return items, nil
}

// ReplayDelivery re-transmits a previously recorded sanitized payload for
// webhookID through the SSRF-guarded HTTP client with a fresh delivery UUID
// and fresh HMAC signature, records a new delivery row referencing the
// original delivery, updates last_delivery_*, and audits webhook.delivery_replayed.
func (s *WebhookService) ReplayDelivery(ctx context.Context, actor AuthenticatedUser, webhookID, deliveryID uint64) (model.GovernanceWebhookDelivery, error) {
	if actor.ID == 0 || webhookID == 0 || deliveryID == 0 {
		return model.GovernanceWebhookDelivery{}, fmt.Errorf("%w: valid webhook id, delivery id, and actor are required", ErrValidationFailed)
	}
	rec, err := s.repo.GetWebhookByID(ctx, webhookID)
	if err != nil {
		return model.GovernanceWebhookDelivery{}, err
	}
	orig, err := s.repo.GetDeliveryByID(ctx, webhookID, deliveryID)
	if err != nil {
		return model.GovernanceWebhookDelivery{}, err
	}
	secret, err := s.cipher.Decrypt(rec.SigningSecretCiphertext)
	if err != nil {
		return model.GovernanceWebhookDelivery{}, fmt.Errorf("decrypt webhook signing secret: %w", err)
	}
	if s.deliverer == nil {
		return model.GovernanceWebhookDelivery{}, errors.New("webhook dispatcher unavailable")
	}

	outcome := s.deliverer.SendReplay(ctx, rec.URL, secret, orig.EventType, []byte(orig.PayloadJSON))
	replayedFrom := orig.ID
	deliveryRec := webhook.DeliveryRecordInput{
		WebhookID:      rec.ID,
		DeliveryUUID:   outcome.DeliveryUUID,
		EventType:      orig.EventType,
		PayloadFormat:  orig.PayloadFormat,
		Status:         outcome.Status,
		HTTPStatus:     outcome.HTTPStatus,
		Attempts:       1,
		ErrorSummary:   outcome.ErrorSummary,
		PayloadJSON:    orig.PayloadJSON,
		ReplayedFromID: &replayedFrom,
		CreatedAt:      outcome.StartedAt,
		CompletedAt:    outcome.CompletedAt,
	}
	changes := []model.AuditChange{
		{Field: "webhookId", Operation: model.AuditChangeUpdate, After: rec.ID},
		{Field: "replayedFromDeliveryId", Operation: model.AuditChangeAdd, After: orig.ID},
		{Field: "deliveryUuid", Operation: model.AuditChangeAdd, After: outcome.DeliveryUUID},
		{Field: "eventType", Operation: model.AuditChangeAdd, After: orig.EventType},
		{Field: "status", Operation: model.AuditChangeAdd, After: outcome.Status},
	}
	if outcome.HTTPStatus != nil {
		changes = append(changes, model.AuditChange{
			Field:     "httpStatus",
			Operation: model.AuditChangeAdd,
			After:     *outcome.HTTPStatus,
		})
	}
	return s.repo.RecordReplayDeliveryWithAudit(ctx, actor.ID, deliveryRec, changes)
}

func validateWebhookPayloadFormat(raw string) (string, error) {
	normalized := strings.TrimSpace(strings.ToLower(raw))
	if !model.IsSupportedGovernanceWebhookPayloadFormat(normalized) {
		return "", fmt.Errorf("%w: payloadFormat must be one of controlhub, slack, feishu, or dingtalk", ErrValidationFailed)
	}
	return normalized, nil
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
