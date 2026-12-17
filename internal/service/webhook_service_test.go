package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/webhook"
)

type memWebhookRepo struct {
	records     map[uint64]model.GovernanceWebhookRecord
	deliveries  map[uint64][]model.GovernanceWebhookDelivery
	nextID      uint64
	nextDelivID uint64
	auditEvents []string
	auditFields []string
}

func newMemWebhookRepo() *memWebhookRepo {
	return &memWebhookRepo{
		records:     make(map[uint64]model.GovernanceWebhookRecord),
		deliveries:  make(map[uint64][]model.GovernanceWebhookDelivery),
		nextID:      1,
		nextDelivID: 1,
	}
}

func (r *memWebhookRepo) ListWebhooks(context.Context) ([]model.GovernanceWebhook, error) {
	out := make([]model.GovernanceWebhook, 0, len(r.records))
	for _, rec := range r.records {
		out = append(out, rec.GovernanceWebhook)
	}
	return out, nil
}

func (r *memWebhookRepo) GetWebhookByID(_ context.Context, id uint64) (*model.GovernanceWebhookRecord, error) {
	rec, ok := r.records[id]
	if !ok {
		return nil, ErrWebhookNotFound
	}
	cp := rec
	return &cp, nil
}

func (r *memWebhookRepo) CreateWebhookWithAudit(_ context.Context, actorUserID uint64, name, u string, sealFn WebhookCreateSealFunc, events []string, payloadFormat string, active bool, teamID *uint64, changes []model.AuditChange) (model.GovernanceWebhook, error) {
	id := r.nextID
	r.nextID++
	urlCT, ct, err := sealFn(id)
	if err != nil {
		return model.GovernanceWebhook{}, err
	}
	now := time.Now().UTC()
	rec := model.GovernanceWebhookRecord{
		GovernanceWebhook: model.GovernanceWebhook{
			ID:               id,
			Name:             name,
			URL:              u,
			HasSigningSecret: true,
			EventTypes:       events,
			PayloadFormat:    payloadFormat,
			IsActive:         active,
			TeamID:           teamID,
			CreatedByUserID:  actorUserID,
			CreatedAt:        now,
			UpdatedAt:        now,
		},
		URLCiphertext:           urlCT,
		SigningSecretCiphertext: ct,
	}
	r.records[id] = rec
	r.auditEvents = append(r.auditEvents, "webhook.created")
	for _, c := range changes {
		r.auditFields = append(r.auditFields, c.Field)
	}
	return rec.GovernanceWebhook, nil
}

func (r *memWebhookRepo) UpdateWebhookWithAudit(_ context.Context, _ uint64, id uint64, patch WebhookUpdatePatch, changes []model.AuditChange) (model.GovernanceWebhook, error) {
	rec, ok := r.records[id]
	if !ok {
		return model.GovernanceWebhook{}, ErrWebhookNotFound
	}
	if patch.Name != nil {
		rec.Name = *patch.Name
	}
	if patch.URL != nil {
		rec.URL = *patch.URL
	}
	if patch.URLCiphertext != nil {
		rec.URLCiphertext = *patch.URLCiphertext
	}
	if patch.SigningSecretCiphertext != nil {
		rec.SigningSecretCiphertext = *patch.SigningSecretCiphertext
	}
	if patch.EventTypes != nil {
		rec.EventTypes = *patch.EventTypes
	}
	if patch.PayloadFormat != nil {
		rec.PayloadFormat = *patch.PayloadFormat
	}
	if patch.IsActive != nil {
		rec.IsActive = *patch.IsActive
	}
	r.records[id] = rec
	r.auditEvents = append(r.auditEvents, "webhook.updated")
	for _, c := range changes {
		r.auditFields = append(r.auditFields, c.Field)
	}
	return rec.GovernanceWebhook, nil
}

func (r *memWebhookRepo) DeleteWebhookWithAudit(_ context.Context, _ uint64, id uint64, _ []model.AuditChange) error {
	if _, ok := r.records[id]; !ok {
		return ErrWebhookNotFound
	}
	delete(r.records, id)
	delete(r.deliveries, id)
	r.auditEvents = append(r.auditEvents, "webhook.deleted")
	return nil
}

func (r *memWebhookRepo) RewrapWebhooksWithAudit(_ context.Context, primaryKeyID string, _ uint64, rewrapFn WebhookRewrapFunc) (model.QueryCredentialSecretRewrapResult, error) {
	res := model.QueryCredentialSecretRewrapResult{
		PrimaryKeyID: primaryKeyID,
		TotalCount:   len(r.records),
	}
	for id, rec := range r.records {
		newURL, newURLCT, newSigCT, changed, err := rewrapFn(WebhookRewrapRow{
			ID:                      id,
			URL:                     rec.URL,
			URLCiphertext:           rec.URLCiphertext,
			SigningSecretCiphertext: rec.SigningSecretCiphertext,
		})
		if err != nil {
			return model.QueryCredentialSecretRewrapResult{}, err
		}
		if !changed {
			res.SkippedCount++
			continue
		}
		rec.URL = newURL
		rec.URLCiphertext = newURLCT
		rec.SigningSecretCiphertext = newSigCT
		r.records[id] = rec
		res.RewrappedCount++
	}
	r.auditEvents = append(r.auditEvents, "governance_webhook.vault_rewrapped")
	return res, nil
}

func (r *memWebhookRepo) ListDeliveries(_ context.Context, webhookID uint64, limit int) ([]model.GovernanceWebhookDelivery, error) {
	list := r.deliveries[webhookID]
	out := make([]model.GovernanceWebhookDelivery, 0, len(list))
	for i := len(list) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, list[i])
	}
	return out, nil
}

func (r *memWebhookRepo) GetDeliveryByID(_ context.Context, webhookID, deliveryID uint64) (*model.GovernanceWebhookDelivery, error) {
	for _, d := range r.deliveries[webhookID] {
		if d.ID == deliveryID {
			cp := d
			return &cp, nil
		}
	}
	return nil, ErrWebhookDeliveryNotFound
}

func (r *memWebhookRepo) RecordReplayDeliveryWithAudit(_ context.Context, _ uint64, rec webhook.DeliveryRecordInput, changes []model.AuditChange) (model.GovernanceWebhookDelivery, error) {
	id := r.nextDelivID
	r.nextDelivID++
	d := model.GovernanceWebhookDelivery{
		ID:             id,
		WebhookID:      rec.WebhookID,
		DeliveryUUID:   rec.DeliveryUUID,
		EventType:      rec.EventType,
		PayloadFormat:  rec.PayloadFormat,
		Status:         rec.Status,
		HTTPStatus:     rec.HTTPStatus,
		Attempts:       rec.Attempts,
		ErrorSummary:   rec.ErrorSummary,
		PayloadJSON:    rec.PayloadJSON,
		ReplayedFromID: rec.ReplayedFromID,
		CreatedAt:      rec.CreatedAt,
		CompletedAt:    rec.CompletedAt,
	}
	r.deliveries[rec.WebhookID] = append(r.deliveries[rec.WebhookID], d)
	r.auditEvents = append(r.auditEvents, "webhook.delivery_replayed")
	for _, c := range changes {
		r.auditFields = append(r.auditFields, c.Field)
	}
	return d, nil
}

type stubWebhookDeliverer struct {
	lastSecret        string
	lastPayloadFormat string
	lastEventType     string
	lastReplayPayload string
	result            model.GovernanceWebhookTestResult
	replayOutcome     webhook.ReplaySendOutcome
}

func (s *stubWebhookDeliverer) DeliverTest(_ context.Context, _ uint64, _, secret, payloadFormat string, _ uint64, eventType string) model.GovernanceWebhookTestResult {
	s.lastSecret = secret
	s.lastPayloadFormat = payloadFormat
	s.lastEventType = eventType
	return s.result
}

func (s *stubWebhookDeliverer) SendReplay(_ context.Context, _, secret, payloadFormat, _ string, payloadJSON []byte) webhook.ReplaySendOutcome {
	s.lastSecret = secret
	s.lastPayloadFormat = payloadFormat
	s.lastReplayPayload = string(payloadJSON)
	if s.replayOutcome.DeliveryUUID == "" {
		code := 200
		now := time.Now().UTC()
		return webhook.ReplaySendOutcome{
			DeliveryUUID: "whd_replayed_1",
			Status:       "succeeded",
			HTTPStatus:   &code,
			StartedAt:    now,
			CompletedAt:  now,
		}
	}
	return s.replayOutcome
}

func TestWebhookService_LifecycleSSRFAndSecretIsolation(t *testing.T) {
	cipher, err := webhook.NewSecretCipher("service-test-secret")
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}
	repo := newMemWebhookRepo()
	deliv := &stubWebhookDeliverer{result: model.GovernanceWebhookTestResult{Delivered: true, DeliveryID: "whd_1"}}
	svc := NewWebhookService(repo, cipher, deliv, false)
	admin := AuthenticatedUser{ID: 1, Role: "admin"}

	// SSRF private IP blocked with ErrWebhookURLForbidden
	if _, err := svc.Create(context.Background(), admin, model.GovernanceWebhookCreateInput{
		Name:          "bad-hook",
		URL:           "https://169.254.169.254/latest/meta-data",
		SigningSecret: "whsec_0123456789abcdef",
		EventTypes:    []string{model.WebhookEventQueryKilled},
	}); !errors.Is(err, ErrWebhookURLForbidden) {
		t.Fatalf("private IP err = %v, want ErrWebhookURLForbidden", err)
	}

	// Short signing secret rejected
	if _, err := svc.Create(context.Background(), admin, model.GovernanceWebhookCreateInput{
		Name:          "short-secret",
		URL:           "https://hooks.example.com/events",
		SigningSecret: "short",
		EventTypes:    []string{model.WebhookEventQueryKilled},
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("short secret err = %v, want ErrValidationFailed", err)
	}

	// Unsupported event type rejected
	if _, err := svc.Create(context.Background(), admin, model.GovernanceWebhookCreateInput{
		Name:          "bad-event",
		URL:           "https://hooks.example.com/events",
		SigningSecret: "whsec_0123456789abcdef",
		EventTypes:    []string{"arbitrary.event"},
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("unsupported event err = %v, want ErrValidationFailed", err)
	}

	// Valid create encrypts at rest and never puts plaintext secret in storage or audit changes
	created, err := svc.Create(context.Background(), admin, model.GovernanceWebhookCreateInput{
		Name:          "PagerDuty Bridge",
		URL:           "https://hooks.example.com/controlhub",
		SigningSecret: "whsec_secret_never_exposed_1234",
		EventTypes:    []string{model.WebhookEventQueryKilled, model.WebhookEventQueryKilled, model.WebhookEventUserCreated},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !created.HasSigningSecret || len(created.EventTypes) != 2 {
		t.Fatalf("unexpected created webhook: %+v", created)
	}
	stored := repo.records[created.ID]
	if strings.Contains(stored.SigningSecretCiphertext, "whsec_secret_never_exposed_1234") {
		t.Fatal("stored ciphertext must never contain plaintext secret")
	}

	// TestPing decrypts and passes secret to deliverer (empty eventType defaults to webhook.test)
	ping, err := svc.TestPing(context.Background(), admin, created.ID, "")
	if err != nil || !ping.Delivered || deliv.lastSecret != "whsec_secret_never_exposed_1234" || deliv.lastEventType != model.WebhookEventTestPing {
		t.Fatalf("TestPing = %+v err=%v lastSecret=%q lastEventType=%q", ping, err, deliv.lastSecret, deliv.lastEventType)
	}
	// Supported preview event types pass through cleanly; invalid eventType fails validation.
	if _, err := svc.TestPing(context.Background(), admin, created.ID, model.WebhookEventDataExportSubmitted); err != nil || deliv.lastEventType != model.WebhookEventDataExportSubmitted {
		t.Fatalf("TestPing(data_export.submitted) err=%v lastEventType=%q", err, deliv.lastEventType)
	}
	if _, err := svc.TestPing(context.Background(), admin, created.ID, model.WebhookEventDBHealthDigest); err != nil || deliv.lastEventType != model.WebhookEventDBHealthDigest {
		t.Fatalf("TestPing(db.health_digest) err=%v lastEventType=%q", err, deliv.lastEventType)
	}
	if _, err := svc.TestPing(context.Background(), admin, created.ID, "arbitrary.unsupported"); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("TestPing(invalid) err = %v, want ErrValidationFailed", err)
	}

	// Rotate secret records only boolean flag in audit
	rotated := "whsec_rotated_secret_9876543210"
	active := false
	updated, err := svc.Update(context.Background(), admin, created.ID, model.GovernanceWebhookUpdateInput{
		SigningSecret: &rotated,
		IsActive:      &active,
	})
	if err != nil || updated.IsActive {
		t.Fatalf("Update = %+v err=%v", updated, err)
	}

	// Delete removes webhook
	if err := svc.Delete(context.Background(), admin, created.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := svc.Delete(context.Background(), admin, created.ID); !errors.Is(err, ErrWebhookNotFound) {
		t.Fatalf("second Delete err = %v, want ErrWebhookNotFound", err)
	}
}

func TestWebhookService_PayloadFormatsDeliveriesAndReplay(t *testing.T) {
	cipher, err := webhook.NewSecretCipher("service-test-secret")
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}
	repo := newMemWebhookRepo()
	deliv := &stubWebhookDeliverer{result: model.GovernanceWebhookTestResult{Delivered: true, DeliveryID: "whd_1"}}
	svc := NewWebhookService(repo, cipher, deliv, false)
	admin := AuthenticatedUser{ID: 1, Role: "admin"}

	// Invalid payload format rejected.
	badFmt := "xml"
	if _, err := svc.Create(context.Background(), admin, model.GovernanceWebhookCreateInput{
		Name:          "Bad Format",
		URL:           "https://hooks.example.com/controlhub",
		SigningSecret: "whsec_0123456789abcdef",
		EventTypes:    []string{model.WebhookEventUserCreated},
		PayloadFormat: &badFmt,
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("invalid payloadFormat err = %v, want ErrValidationFailed", err)
	}

	// Create Slack webhook.
	slackFmt := model.WebhookPayloadFormatSlack
	created, err := svc.Create(context.Background(), admin, model.GovernanceWebhookCreateInput{
		Name:          "Slack Ops",
		URL:           "https://hooks.example.com/slack",
		SigningSecret: "whsec_slack_secret_123456",
		EventTypes:    []string{model.WebhookEventUserCreated},
		PayloadFormat: &slackFmt,
	})
	if err != nil || created.PayloadFormat != model.WebhookPayloadFormatSlack {
		t.Fatalf("Create slack webhook = %+v err=%v", created, err)
	}
	if _, err := svc.TestPing(context.Background(), admin, created.ID, ""); err != nil || deliv.lastPayloadFormat != model.WebhookPayloadFormatSlack {
		t.Fatalf("TestPing payloadFormat = %q err=%v", deliv.lastPayloadFormat, err)
	}

	// Seed a delivery record and verify listing + replay.
	code500 := 500
	now := time.Now().UTC()
	repo.deliveries[created.ID] = append(repo.deliveries[created.ID], model.GovernanceWebhookDelivery{
		ID:            10,
		WebhookID:     created.ID,
		DeliveryUUID:  "whd_orig_10",
		EventType:     model.WebhookEventUserCreated,
		PayloadFormat: model.WebhookPayloadFormatSlack,
		Status:        "failed",
		HTTPStatus:    &code500,
		Attempts:      3,
		ErrorSummary:  "http_500",
		PayloadJSON:   `{"text":"[ControlHub] user.created"}`,
		CreatedAt:     now,
		CompletedAt:   now,
	})

	items, err := svc.ListDeliveries(context.Background(), created.ID, 50)
	if err != nil || len(items) != 1 || items[0].ID != 10 {
		t.Fatalf("ListDeliveries = %+v err=%v", items, err)
	}
	if _, err := svc.ListDeliveries(context.Background(), 999, 50); !errors.Is(err, ErrWebhookNotFound) {
		t.Fatalf("ListDeliveries missing webhook err = %v, want ErrWebhookNotFound", err)
	}

	replayed, err := svc.ReplayDelivery(context.Background(), admin, created.ID, 10)
	if err != nil {
		t.Fatalf("ReplayDelivery: %v", err)
	}
	if replayed.ReplayedFromID == nil || *replayed.ReplayedFromID != 10 || replayed.Status != "succeeded" || deliv.lastReplayPayload != `{"text":"[ControlHub] user.created"}` {
		t.Fatalf("unexpected replay result: %+v payload=%q", replayed, deliv.lastReplayPayload)
	}
	if _, err := svc.ReplayDelivery(context.Background(), admin, created.ID, 9999); !errors.Is(err, ErrWebhookDeliveryNotFound) {
		t.Fatalf("missing delivery err = %v, want ErrWebhookDeliveryNotFound", err)
	}
}

func TestWebhookService_RewrapBackfillsPlaintextAndReRedactsPathSecrets(t *testing.T) {
	cipher, err := webhook.NewSecretCipher("service-test-secret")
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}
	repo := newMemWebhookRepo()
	svc := NewWebhookService(repo, cipher, nil, false)
	admin := AuthenticatedUser{ID: 1, Role: "admin"}
	editor := AuthenticatedUser{ID: 2, Role: "editor"}

	// Non-admin rejected with ErrQueryCredentialForbidden.
	if _, err := svc.RewrapAll(context.Background(), editor); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("editor RewrapAll err = %v, want ErrQueryCredentialForbidden", err)
	}

	// Row 1: legacy pre-00052 plaintext Feishu row (url_ciphertext == "").
	sigCT, _ := cipher.EncryptSigningSecret(1, "whsec_legacy_feishu_123456")
	repo.records[1] = model.GovernanceWebhookRecord{
		GovernanceWebhook: model.GovernanceWebhook{
			ID:            1,
			Name:          "Legacy Feishu",
			URL:           "https://open.feishu.cn/open-apis/bot/v2/hook/legacy-feishu-token-9999",
			PayloadFormat: model.WebhookPayloadFormatFeishu,
			IsActive:      true,
		},
		URLCiphertext:           "",
		SigningSecretCiphertext: sigCT,
	}

	// Row 2: encrypted Slack row whose stored display URL still had unredacted path segments.
	rawSlack := "https://hooks.slack.com/services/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7"
	slackURLCT, _ := cipher.EncryptURL(2, rawSlack)
	repo.records[2] = model.GovernanceWebhookRecord{
		GovernanceWebhook: model.GovernanceWebhook{
			ID:            2,
			Name:          "Unredacted Slack",
			URL:           rawSlack,
			PayloadFormat: model.WebhookPayloadFormatSlack,
			IsActive:      true,
		},
		URLCiphertext:           slackURLCT,
		SigningSecretCiphertext: sigCT,
	}

	// Row 3: already encrypted & redacted row -> skipped.
	cleanURL := "https://hooks.example.com/webhooks/controlhub"
	cleanURLCT, _ := cipher.EncryptURL(3, cleanURL)
	repo.records[3] = model.GovernanceWebhookRecord{
		GovernanceWebhook: model.GovernanceWebhook{
			ID:            3,
			Name:          "Clean Hook",
			URL:           cleanURL,
			PayloadFormat: model.WebhookPayloadFormatControlHub,
			IsActive:      true,
		},
		URLCiphertext:           cleanURLCT,
		SigningSecretCiphertext: sigCT,
	}

	res, err := svc.RewrapAll(context.Background(), admin)
	if err != nil {
		t.Fatalf("RewrapAll: %v", err)
	}
	if res.TotalCount != 3 || res.RewrappedCount != 2 || res.SkippedCount != 1 {
		t.Fatalf("first RewrapAll = %+v, want total=3 rewrapped=2 skipped=1", res)
	}
	if repo.records[1].URL != "https://open.feishu.cn/open-apis/bot/v2/hook/****9999" || repo.records[1].URLCiphertext == "" {
		t.Fatalf("legacy Feishu row not backfilled/redacted: %+v", repo.records[1])
	}
	if dec, err := cipher.DecryptURL(1, repo.records[1].URLCiphertext); err != nil || dec != "https://open.feishu.cn/open-apis/bot/v2/hook/legacy-feishu-token-9999" {
		t.Fatalf("decrypted legacy Feishu URL = (%q, %v)", dec, err)
	}
	if repo.records[2].URL != "https://hooks.slack.com/services/****/****/****7777" {
		t.Fatalf("unredacted Slack display URL not fixed: %q", repo.records[2].URL)
	}

	// Second pass is an idempotent no-op.
	res2, err := svc.RewrapAll(context.Background(), admin)
	if err != nil {
		t.Fatalf("second RewrapAll: %v", err)
	}
	if res2.TotalCount != 3 || res2.RewrappedCount != 0 || res2.SkippedCount != 3 {
		t.Fatalf("second RewrapAll = %+v, want total=3 rewrapped=0 skipped=3", res2)
	}
}
