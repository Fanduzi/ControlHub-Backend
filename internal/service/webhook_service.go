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
	// ErrWebhookFormatChanged refuses replaying a stored delivery after the
	// webhook's payloadFormat was changed to a different provider format (HTTP 409).
	ErrWebhookFormatChanged = errors.New("webhook payload format changed since original delivery")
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
	URLCiphertext           *string
	SigningSecretCiphertext *string
	EventTypes              *[]string
	PayloadFormat           *string
	IsActive                *bool
	TeamID                  *uint64
	TeamIDSet               bool
}

// WebhookRewrapRow holds the encrypted and display fields inspected during an
// atomic vault rewrap and legacy plaintext URL backfill pass.
type WebhookRewrapRow struct {
	ID                      uint64
	URL                     string
	URLCiphertext           string
	SigningSecretCiphertext string
}

// WebhookRewrapFunc computes updated display URL and ciphertexts for one
// governance_webhooks row inside an atomic FOR UPDATE transaction.
type WebhookRewrapFunc func(row WebhookRewrapRow) (newURL, newURLCiphertext, newSigningCiphertext string, changed bool, err error)

// WebhookCreateSealFunc seals the destination URL and HMAC signing secret
// bound strictly to the newly inserted governance_webhooks row ID inside the
// same atomic SQL transaction.
type WebhookCreateSealFunc func(webhookID uint64) (urlCiphertext, signingSecretCiphertext string, err error)

// WebhookRepository defines durable CRUD persistence for governed webhooks and
// their delivery history.
type WebhookRepository interface {
	ListWebhooks(ctx context.Context) ([]model.GovernanceWebhook, error)
	GetWebhookByID(ctx context.Context, id uint64) (*model.GovernanceWebhookRecord, error)
	CreateWebhookWithAudit(
		ctx context.Context,
		actorUserID uint64,
		name, redactedURL string,
		sealFn WebhookCreateSealFunc,
		eventTypes []string,
		payloadFormat string,
		isActive bool,
		teamID *uint64,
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
	RewrapWebhooksWithAudit(
		ctx context.Context,
		primaryKeyID string,
		actorUserID uint64,
		rewrapFn WebhookRewrapFunc,
	) (model.QueryCredentialSecretRewrapResult, error)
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
	DeliverTest(ctx context.Context, webhookID uint64, targetURL, signingSecret, payloadFormat string, actorUserID uint64, eventType string) model.GovernanceWebhookTestResult
	SendReplay(ctx context.Context, targetURL, signingSecret, payloadFormat, eventType string, payloadJSON []byte) webhook.ReplaySendOutcome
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
	for i := range items {
		items[i].URL = webhook.RedactURL(items[i].URL)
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
	payloadFormat := model.WebhookPayloadFormatControlHub
	if input.PayloadFormat != nil {
		pf, err := validateWebhookPayloadFormat(*input.PayloadFormat)
		if err != nil {
			return model.GovernanceWebhook{}, err
		}
		payloadFormat = pf
	}
	normalizedURL, err := validateWebhookURLForFormat(input.URL, payloadFormat, s.allowPrivate)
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
	if input.TeamID != nil && *input.TeamID == 0 {
		return model.GovernanceWebhook{}, fmt.Errorf("%w: teamId must be a positive integer", ErrValidationFailed)
	}

	redactedURL := webhook.RedactURL(normalizedURL)
	sealFn := func(webhookID uint64) (string, string, error) {
		urlCiphertext, err := s.cipher.EncryptURL(webhookID, normalizedURL)
		if err != nil {
			return "", "", fmt.Errorf("encrypt webhook url: %w", err)
		}
		ciphertext, err := s.cipher.EncryptSigningSecret(webhookID, secret)
		if err != nil {
			return "", "", fmt.Errorf("encrypt webhook secret: %w", err)
		}
		return urlCiphertext, ciphertext, nil
	}

	changes := []model.AuditChange{
		{Field: "name", Operation: model.AuditChangeAdd, After: name},
		{Field: "url", Operation: model.AuditChangeAdd, After: redactedURL},
		{Field: "eventTypes", Operation: model.AuditChangeAdd, After: events},
		{Field: "payloadFormat", Operation: model.AuditChangeAdd, After: payloadFormat},
		{Field: "isActive", Operation: model.AuditChangeAdd, After: isActive},
	}
	if input.TeamID != nil {
		changes = append(changes, model.AuditChange{Field: "teamId", Operation: model.AuditChangeAdd, After: *input.TeamID})
	}
	created, err := s.repo.CreateWebhookWithAudit(ctx, actor.ID, name, redactedURL, sealFn, events, payloadFormat, isActive, input.TeamID, changes)
	if err != nil {
		return model.GovernanceWebhook{}, err
	}
	created.URL = webhook.RedactURL(created.URL)
	return created, nil
}

func (s *WebhookService) Update(ctx context.Context, actor AuthenticatedUser, id uint64, input model.GovernanceWebhookUpdateInput) (model.GovernanceWebhook, error) {
	if actor.ID == 0 || id == 0 {
		return model.GovernanceWebhook{}, fmt.Errorf("%w: valid webhook id and actor are required", ErrValidationFailed)
	}
	if input.Name == nil && input.URL == nil && input.SigningSecret == nil && input.EventTypes == nil && input.PayloadFormat == nil && input.IsActive == nil && !input.TeamIDSet {
		return model.GovernanceWebhook{}, fmt.Errorf("%w: at least one field must be provided", ErrValidationFailed)
	}

	existing, err := s.repo.GetWebhookByID(ctx, id)
	if err != nil {
		return model.GovernanceWebhook{}, err
	}

	var patch WebhookUpdatePatch
	var changes []model.AuditChange

	effectiveFormat := existing.PayloadFormat
	if !model.IsSupportedGovernanceWebhookPayloadFormat(effectiveFormat) {
		effectiveFormat = model.WebhookPayloadFormatControlHub
	}
	if input.PayloadFormat != nil {
		pf, err := validateWebhookPayloadFormat(*input.PayloadFormat)
		if err != nil {
			return model.GovernanceWebhook{}, err
		}
		effectiveFormat = pf
		patch.PayloadFormat = &pf
		if pf != existing.PayloadFormat {
			changes = append(changes, model.AuditChange{Field: "payloadFormat", Operation: model.AuditChangeUpdate, Before: existing.PayloadFormat, After: pf})
		}
	}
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
		u, err := validateWebhookURLForFormat(*input.URL, effectiveFormat, s.allowPrivate)
		if err != nil {
			return model.GovernanceWebhook{}, err
		}
		urlCT, err := s.cipher.EncryptURL(id, u)
		if err != nil {
			return model.GovernanceWebhook{}, fmt.Errorf("encrypt updated webhook url: %w", err)
		}
		redacted := webhook.RedactURL(u)
		patch.URL = &redacted
		patch.URLCiphertext = &urlCT
		changes = append(changes, model.AuditChange{Field: "url", Operation: model.AuditChangeUpdate, Before: webhook.RedactURL(existing.URL), After: redacted})
	} else if input.PayloadFormat != nil {
		rawExistingURL, err := s.decryptWebhookURL(*existing)
		if err != nil {
			return model.GovernanceWebhook{}, err
		}
		if _, err := validateWebhookURLForFormat(rawExistingURL, effectiveFormat, s.allowPrivate); err != nil {
			return model.GovernanceWebhook{}, err
		}
	}
	if input.SigningSecret != nil {
		secret, err := validateWebhookSecret(*input.SigningSecret)
		if err != nil {
			return model.GovernanceWebhook{}, err
		}
		ct, err := s.cipher.EncryptSigningSecret(id, secret)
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
	if input.TeamIDSet {
		if input.TeamID != nil && *input.TeamID == 0 {
			return model.GovernanceWebhook{}, fmt.Errorf("%w: teamId must be a positive integer", ErrValidationFailed)
		}
		patch.TeamIDSet = true
		patch.TeamID = input.TeamID
		if input.TeamID == nil {
			if existing.TeamID != nil {
				changes = append(changes, model.AuditChange{Field: "teamId", Operation: model.AuditChangeRemove, Before: *existing.TeamID})
			}
		} else {
			if existing.TeamID == nil {
				changes = append(changes, model.AuditChange{Field: "teamId", Operation: model.AuditChangeAdd, After: *input.TeamID})
			} else if *existing.TeamID != *input.TeamID {
				changes = append(changes, model.AuditChange{Field: "teamId", Operation: model.AuditChangeUpdate, Before: *existing.TeamID, After: *input.TeamID})
			}
		}
	}

	updated, err := s.repo.UpdateWebhookWithAudit(ctx, actor.ID, id, patch, changes)
	if err != nil {
		return model.GovernanceWebhook{}, err
	}
	updated.URL = webhook.RedactURL(updated.URL)
	return updated, nil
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
		{Field: "url", Operation: model.AuditChangeRemove, Before: webhook.RedactURL(existing.URL)},
	}
	return s.repo.DeleteWebhookWithAudit(ctx, actor.ID, id, changes)
}

// RewrapAll backfills legacy pre-00052 plaintext webhook URLs into
// url_ciphertext, re-encrypts legacy-keyed webhook URL and signing secret
// ciphertexts under the active primary key, re-redacts drifted display URLs,
// and records a counts-only governance_webhook.vault_rewrapped audit event.
func (s *WebhookService) RewrapAll(ctx context.Context, actor AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error) {
	if !isAdmin(actor) || actor.ID == 0 {
		return model.QueryCredentialSecretRewrapResult{}, ErrQueryCredentialForbidden
	}
	if s.cipher == nil {
		return model.QueryCredentialSecretRewrapResult{}, errors.New("webhook secret cipher is not configured")
	}
	primaryKeyID := s.cipher.PrimaryKeyID()
	return s.repo.RewrapWebhooksWithAudit(ctx, primaryKeyID, actor.ID, func(row WebhookRewrapRow) (string, string, string, bool, error) {
		newURL, newURLCT, newSigCT, changed, err := s.cipher.RewrapRow(row.ID, row.URL, row.URLCiphertext, row.SigningSecretCiphertext)
		if err != nil {
			return "", "", "", false, fmt.Errorf("rewrap governance webhook %d: %w", row.ID, err)
		}
		return newURL, newURLCT, newSigCT, changed, nil
	})
}

func (s *WebhookService) decryptWebhookURL(rec model.GovernanceWebhookRecord) (string, error) {
	if rec.URLCiphertext == "" {
		return rec.URL, nil
	}
	decrypted, err := s.cipher.DecryptURL(rec.ID, rec.URLCiphertext)
	if err != nil {
		return "", fmt.Errorf("decrypt webhook url: %w", err)
	}
	return decrypted, nil
}

func (s *WebhookService) TestPing(ctx context.Context, actor AuthenticatedUser, id uint64, eventType string) (model.GovernanceWebhookTestResult, error) {
	if actor.ID == 0 || id == 0 {
		return model.GovernanceWebhookTestResult{}, fmt.Errorf("%w: valid webhook id and actor are required", ErrValidationFailed)
	}
	normEventType, err := model.NormalizeGovernanceWebhookTestEventType(eventType)
	if err != nil {
		return model.GovernanceWebhookTestResult{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	rec, err := s.repo.GetWebhookByID(ctx, id)
	if err != nil {
		return model.GovernanceWebhookTestResult{}, err
	}
	targetURL, err := s.decryptWebhookURL(*rec)
	if err != nil {
		return model.GovernanceWebhookTestResult{}, err
	}
	secret, err := s.cipher.DecryptSigningSecret(rec.ID, rec.SigningSecretCiphertext)
	if err != nil {
		return model.GovernanceWebhookTestResult{}, fmt.Errorf("decrypt webhook signing secret: %w", err)
	}
	if s.deliverer == nil {
		return model.GovernanceWebhookTestResult{
			Delivered: false,
			ErrorCode: "dispatcher_unavailable",
		}, nil
	}
	return s.deliverer.DeliverTest(ctx, rec.ID, targetURL, secret, rec.PayloadFormat, actor.ID, normEventType), nil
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
	currentFormat := canonicalWebhookFormat(rec.PayloadFormat)
	recordedFormat := canonicalWebhookFormat(orig.PayloadFormat)
	if currentFormat != recordedFormat {
		return model.GovernanceWebhookDelivery{}, ErrWebhookFormatChanged
	}
	targetURL, err := s.decryptWebhookURL(*rec)
	if err != nil {
		return model.GovernanceWebhookDelivery{}, err
	}
	secret, err := s.cipher.DecryptSigningSecret(rec.ID, rec.SigningSecretCiphertext)
	if err != nil {
		return model.GovernanceWebhookDelivery{}, fmt.Errorf("decrypt webhook signing secret: %w", err)
	}
	if s.deliverer == nil {
		return model.GovernanceWebhookDelivery{}, errors.New("webhook dispatcher unavailable")
	}

	outcome := s.deliverer.SendReplay(ctx, targetURL, secret, recordedFormat, orig.EventType, []byte(orig.PayloadJSON))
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

func canonicalWebhookFormat(raw string) string {
	normalized := strings.TrimSpace(strings.ToLower(raw))
	if !model.IsSupportedGovernanceWebhookPayloadFormat(normalized) {
		return model.WebhookPayloadFormatControlHub
	}
	return normalized
}

func validateWebhookPayloadFormat(raw string) (string, error) {
	normalized := strings.TrimSpace(strings.ToLower(raw))
	if !model.IsSupportedGovernanceWebhookPayloadFormat(normalized) {
		return "", fmt.Errorf("%w: payloadFormat must be one of controlhub, slack, feishu, dingtalk, or wecom", ErrValidationFailed)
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

func validateWebhookURLForFormat(raw, format string, allowPrivate bool) (string, error) {
	normalized, err := webhook.ValidateURLForFormat(raw, format, allowPrivate)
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
