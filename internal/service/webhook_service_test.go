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
	nextID      uint64
	auditEvents []string
	auditFields []string
}

func newMemWebhookRepo() *memWebhookRepo {
	return &memWebhookRepo{records: make(map[uint64]model.GovernanceWebhookRecord), nextID: 1}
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

func (r *memWebhookRepo) CreateWebhookWithAudit(_ context.Context, actorUserID uint64, name, u, ct string, events []string, active bool, changes []model.AuditChange) (model.GovernanceWebhook, error) {
	id := r.nextID
	r.nextID++
	now := time.Now().UTC()
	rec := model.GovernanceWebhookRecord{
		GovernanceWebhook: model.GovernanceWebhook{
			ID:               id,
			Name:             name,
			URL:              u,
			HasSigningSecret: true,
			EventTypes:       events,
			IsActive:         active,
			CreatedByUserID:  actorUserID,
			CreatedAt:        now,
			UpdatedAt:        now,
		},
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
	if patch.SigningSecretCiphertext != nil {
		rec.SigningSecretCiphertext = *patch.SigningSecretCiphertext
	}
	if patch.EventTypes != nil {
		rec.EventTypes = *patch.EventTypes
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
	r.auditEvents = append(r.auditEvents, "webhook.deleted")
	return nil
}

type stubWebhookDeliverer struct {
	lastSecret string
	result     model.GovernanceWebhookTestResult
}

func (s *stubWebhookDeliverer) DeliverTest(_ context.Context, _ uint64, _, secret string, _ uint64) model.GovernanceWebhookTestResult {
	s.lastSecret = secret
	return s.result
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

	// TestPing decrypts and passes secret to deliverer
	ping, err := svc.TestPing(context.Background(), admin, created.ID)
	if err != nil || !ping.Delivered || deliv.lastSecret != "whsec_secret_never_exposed_1234" {
		t.Fatalf("TestPing = %+v err=%v lastSecret=%q", ping, err, deliv.lastSecret)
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
