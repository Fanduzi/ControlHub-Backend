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

type stubSecurityPolicyRepo struct {
	policy   model.SecurityPolicy
	enrolled map[uint64]bool
}

func (r *stubSecurityPolicyRepo) IsUserMFAEnrolled(_ context.Context, userID uint64) (bool, error) {
	return r.enrolled[userID], nil
}

func (r *stubSecurityPolicyRepo) GetSecurityPolicy(context.Context) (model.SecurityPolicy, error) {
	return r.policy, nil
}

func (r *stubSecurityPolicyRepo) UpdateSecurityPolicyWithAudit(_ context.Context, actorUserID uint64, req model.UpdateSecurityPolicyRequest) (model.SecurityPolicy, error) {
	now := time.Now().UTC()
	r.policy = model.SecurityPolicy{
		RequireMFAForAdmins:           req.RequireMFAForAdmins,
		RequireMFAForProductionAccess: req.RequireMFAForProductionAccess,
		RequireMFAForAllUsers:         req.RequireMFAForAllUsers,
		AppliesToLocalPasswordLogins:  true,
		UpdatedByUserID:               &actorUserID,
		UpdatedAt:                     &now,
	}
	return r.policy, nil
}

type captureWebhookEmitter struct {
	events []model.GovernanceWebhookEvent
}

func (c *captureWebhookEmitter) Emit(ev model.GovernanceWebhookEvent) {
	c.events = append(c.events, ev)
}

func TestSecurityPolicyService_AntiLockoutAndWebhookEmission(t *testing.T) {
	repo := &stubSecurityPolicyRepo{enrolled: map[uint64]bool{}}
	emitter := &captureWebhookEmitter{}
	svc := NewSecurityPolicyService(repo).WithWebhookEmitter(emitter)

	unenrolledAdmin := AuthenticatedUser{ID: 1, Role: "admin", MFAEnrolled: false}
	if _, err := svc.Update(context.Background(), unenrolledAdmin, model.UpdateSecurityPolicyRequest{RequireMFAForAdmins: true}); !errors.Is(err, ErrActorMFAEnrollmentRequired) {
		t.Fatalf("unenrolled admin enabling requireMfaForAdmins = %v, want ErrActorMFAEnrollmentRequired", err)
	}
	if _, err := svc.Update(context.Background(), unenrolledAdmin, model.UpdateSecurityPolicyRequest{RequireMFAForAllUsers: true}); !errors.Is(err, ErrActorMFAEnrollmentRequired) {
		t.Fatalf("unenrolled admin enabling requireMfaForAllUsers = %v, want ErrActorMFAEnrollmentRequired", err)
	}
	// Enabling only requireMfaForProductionAccess does not lock out /admin/security-policy.
	if _, err := svc.Update(context.Background(), unenrolledAdmin, model.UpdateSecurityPolicyRequest{RequireMFAForProductionAccess: true}); err != nil {
		t.Fatalf("unenrolled admin enabling requireMfaForProductionAccess: %v", err)
	}

	repo.enrolled[1] = true
	enrolledAdmin := AuthenticatedUser{ID: 1, Role: "admin", MFAEnrolled: true}
	saved, err := svc.Update(context.Background(), enrolledAdmin, model.UpdateSecurityPolicyRequest{
		RequireMFAForAdmins:           true,
		RequireMFAForProductionAccess: true,
		RequireMFAForAllUsers:         false,
	})
	if err != nil {
		t.Fatalf("enrolled admin Update: %v", err)
	}
	if !saved.RequireMFAForAdmins || !saved.AppliesToLocalPasswordLogins {
		t.Fatalf("unexpected saved policy: %+v", saved)
	}
	if len(emitter.events) != 2 || emitter.events[1].EventType != model.WebhookEventSecurityPolicyUpdated {
		t.Fatalf("expected security_policy.updated webhook emission, got %+v", emitter.events)
	}
	if _, hasEmail := emitter.events[1].Summary["email"]; hasEmail {
		t.Fatal("security_policy.updated webhook must never carry email")
	}

	me, err := svc.GetForActor(context.Background(), AuthenticatedUser{ID: 2, Role: "editor", MFAEnrolled: false})
	if err != nil {
		t.Fatalf("GetForActor: %v", err)
	}
	if me.MFARequiredForActor || !me.ProductionAccessRequiresMFA || !me.AppliesToLocalPasswordLogins {
		t.Fatalf("unexpected editor GetForActor: %+v", me)
	}
}

type stubWebhookServiceRepo struct {
	rec      *model.GovernanceWebhookRecord
	delivery *model.GovernanceWebhookDelivery
	lastURL  string
	lastCT   string
	changes  []model.AuditChange
}

func (r *stubWebhookServiceRepo) ListWebhooks(context.Context) ([]model.GovernanceWebhook, error) {
	if r.rec == nil {
		return nil, nil
	}
	return []model.GovernanceWebhook{r.rec.GovernanceWebhook}, nil
}

func (r *stubWebhookServiceRepo) GetWebhookByID(context.Context, uint64) (*model.GovernanceWebhookRecord, error) {
	return r.rec, nil
}

func (r *stubWebhookServiceRepo) CreateWebhookWithAudit(_ context.Context, actor uint64, name, redactedURL string, sealFn WebhookCreateSealFunc, events []string, format string, active bool, teamID *uint64, changes []model.AuditChange) (model.GovernanceWebhook, error) {
	urlCiphertext, signingCipher, err := sealFn(1)
	if err != nil {
		return model.GovernanceWebhook{}, err
	}
	r.lastURL = redactedURL
	r.lastCT = urlCiphertext
	r.changes = changes
	wh := model.GovernanceWebhook{
		ID:               1,
		Name:             name,
		URL:              redactedURL,
		HasSigningSecret: true,
		EventTypes:       events,
		PayloadFormat:    format,
		IsActive:         active,
		TeamID:           teamID,
		CreatedByUserID:  actor,
	}
	r.rec = &model.GovernanceWebhookRecord{
		GovernanceWebhook:       wh,
		URLCiphertext:           urlCiphertext,
		SigningSecretCiphertext: signingCipher,
	}
	return wh, nil
}

func (r *stubWebhookServiceRepo) UpdateWebhookWithAudit(_ context.Context, _ uint64, _ uint64, patch WebhookUpdatePatch, changes []model.AuditChange) (model.GovernanceWebhook, error) {
	r.changes = changes
	if patch.PayloadFormat != nil {
		r.rec.PayloadFormat = *patch.PayloadFormat
	}
	if patch.URL != nil {
		r.rec.URL = *patch.URL
	}
	if patch.URLCiphertext != nil {
		r.rec.URLCiphertext = *patch.URLCiphertext
	}
	return r.rec.GovernanceWebhook, nil
}

func (r *stubWebhookServiceRepo) DeleteWebhookWithAudit(context.Context, uint64, uint64, []model.AuditChange) error {
	return nil
}

func (r *stubWebhookServiceRepo) RewrapWebhooksWithAudit(_ context.Context, primaryKeyID string, _ uint64, rewrapFn WebhookRewrapFunc) (model.QueryCredentialSecretRewrapResult, error) {
	res := model.QueryCredentialSecretRewrapResult{PrimaryKeyID: primaryKeyID}
	if r.rec == nil {
		return res, nil
	}
	res.TotalCount = 1
	newURL, newURLCT, newSigCT, changed, err := rewrapFn(WebhookRewrapRow{
		ID:                      r.rec.ID,
		URL:                     r.rec.URL,
		URLCiphertext:           r.rec.URLCiphertext,
		SigningSecretCiphertext: r.rec.SigningSecretCiphertext,
	})
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, err
	}
	if changed {
		r.rec.URL = newURL
		r.rec.URLCiphertext = newURLCT
		r.rec.SigningSecretCiphertext = newSigCT
		res.RewrappedCount = 1
	} else {
		res.SkippedCount = 1
	}
	return res, nil
}

func (r *stubWebhookServiceRepo) ListDeliveries(context.Context, uint64, int) ([]model.GovernanceWebhookDelivery, error) {
	return nil, nil
}

func (r *stubWebhookServiceRepo) GetDeliveryByID(context.Context, uint64, uint64) (*model.GovernanceWebhookDelivery, error) {
	return r.delivery, nil
}

func (r *stubWebhookServiceRepo) RecordReplayDeliveryWithAudit(context.Context, uint64, webhook.DeliveryRecordInput, []model.AuditChange) (model.GovernanceWebhookDelivery, error) {
	return model.GovernanceWebhookDelivery{}, nil
}

func TestWebhookService_EncryptedURLRedactionAndReplayFormatLock(t *testing.T) {
	cipher, err := webhook.NewSecretCipher("webhook-service-unit-secret-0123456789")
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}
	repo := &stubWebhookServiceRepo{}
	svc := NewWebhookService(repo, cipher, nil, false)
	admin := AuthenticatedUser{ID: 1, Role: "admin"}

	wecomFmt := model.WebhookPayloadFormatWeCom
	rawSecretURL := "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=secret-wecom-token-1234abcd"
	created, err := svc.Create(context.Background(), admin, model.GovernanceWebhookCreateInput{
		Name:          "WeCom Security Alerts",
		URL:           rawSecretURL,
		SigningSecret: "whsec_unit_test_secret_0123456789",
		EventTypes:    []string{model.WebhookEventSecurityPolicyUpdated, model.WebhookEventTeamMembershipChanged, model.WebhookEventWorkbookEngineUpdated},
		PayloadFormat: &wecomFmt,
	})
	if err != nil {
		t.Fatalf("Create wecom webhook: %v", err)
	}
	if strings.Contains(created.URL, "secret-wecom-token") || !strings.Contains(created.URL, "key=****abcd") {
		t.Fatalf("returned URL leaked secret or failed redaction: %q", created.URL)
	}
	if repo.lastCT == "" || strings.Contains(repo.lastCT, "secret-wecom-token") {
		t.Fatal("URLCiphertext must be encrypted and non-empty")
	}
	decryptedURL, err := cipher.DecryptURL(created.ID, repo.lastCT)
	if err != nil || decryptedURL != rawSecretURL {
		t.Fatalf("Decrypt(URLCiphertext) = (%q, %v), want original URL", decryptedURL, err)
	}
	for _, ch := range repo.changes {
		if strings.Contains(strings.ToLower(stringifyAny(ch.After)), "secret-wecom-token") {
			t.Fatalf("audit change leaked raw webhook key: %+v", ch)
		}
	}

	// Changing payloadFormat from wecom to slack must cause replay of an older wecom delivery to return ErrWebhookFormatChanged.
	slackFmt := model.WebhookPayloadFormatSlack
	if _, err := svc.Update(context.Background(), admin, 1, model.GovernanceWebhookUpdateInput{PayloadFormat: &slackFmt}); err != nil {
		t.Fatalf("Update payloadFormat to slack: %v", err)
	}
	repo.delivery = &model.GovernanceWebhookDelivery{
		ID:            10,
		WebhookID:     1,
		EventType:     model.WebhookEventSecurityPolicyUpdated,
		PayloadFormat: model.WebhookPayloadFormatWeCom,
		PayloadJSON:   `{"msgtype":"markdown","markdown":{"content":"hi"}}`,
	}
	if _, err := svc.ReplayDelivery(context.Background(), admin, 1, 10); !errors.Is(err, ErrWebhookFormatChanged) {
		t.Fatalf("ReplayDelivery after format change = %v, want ErrWebhookFormatChanged", err)
	}
}

func stringifyAny(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func TestWorkbookReadPaths_RequireMFAForProductionTarget(t *testing.T) {
	targets := fakeTargetRepo{
		targets: []model.QueryTarget{
			{
				ResourceID:      101,
				DisplayName:     "prod-ch-01",
				EnvironmentSlug: "prod",
				EnvironmentTier: model.EnvironmentTierProduction,
				ConnectionContext: model.QueryTargetConnectionContext{
					Engine: "clickhouse",
					Host:   "127.0.0.1",
					Port:   9000,
				},
			},
			{
				ResourceID:      102,
				DisplayName:     "prod-redis-01",
				EnvironmentSlug: "prod",
				EnvironmentTier: model.EnvironmentTierProduction,
				ConnectionContext: model.QueryTargetConnectionContext{
					Engine: "redis",
					Host:   "127.0.0.1",
					Port:   6379,
				},
			},
		},
	}
	execSvc := NewQueryExecutionService(targets, &fakeExecRepo{}, nil, nil, nil, &fakeClock{t: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}, nil, nil)
	chPreview := NewCHPreview("", execSvc, nil)
	redisWS := NewRedisWorksheet("", execSvc)

	baseCtx := model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope())
	unenrolledCtx := WithActorMFAState(baseCtx, false, true)
	enrolledCtx := WithActorMFAState(baseCtx, true, true)
	userID := model.QueryExecutionIdentity{Kind: model.QueryExecutionActorUser, ID: 7}

	// Unenrolled operator MUST receive ErrMFAEnrollmentRequired on all 3 read paths.
	if _, err := chPreview.Catalog(unenrolledCtx, userID, 101); !errors.Is(err, ErrMFAEnrollmentRequired) {
		t.Fatalf("CHPreview.Catalog unenrolled prod = %v, want ErrMFAEnrollmentRequired", err)
	}
	if _, err := chPreview.Preview(unenrolledCtx, 7, 101, CHPreviewRequest{Generation: "g1", Table: "t1", Columns: []string{"c1"}, Limit: 10}); !errors.Is(err, ErrMFAEnrollmentRequired) {
		t.Fatalf("CHPreview.Preview unenrolled prod = %v, want ErrMFAEnrollmentRequired", err)
	}
	if _, err := redisWS.SearchKeys(unenrolledCtx, userID, 102, "order:*"); !errors.Is(err, ErrMFAEnrollmentRequired) {
		t.Fatalf("RedisWorksheet.SearchKeys unenrolled prod = %v, want ErrMFAEnrollmentRequired", err)
	}

	// Enrolled operator clears the MFA gate (subsequent error is approval/config not MFA).
	if _, err := chPreview.Catalog(enrolledCtx, userID, 101); errors.Is(err, ErrMFAEnrollmentRequired) {
		t.Fatalf("CHPreview.Catalog enrolled prod unexpectedly returned ErrMFAEnrollmentRequired")
	}
	if _, err := chPreview.Preview(enrolledCtx, 7, 101, CHPreviewRequest{Generation: "g1", Table: "t1", Columns: []string{"c1"}, Limit: 10}); errors.Is(err, ErrMFAEnrollmentRequired) {
		t.Fatalf("CHPreview.Preview enrolled prod unexpectedly returned ErrMFAEnrollmentRequired")
	}
	if _, err := redisWS.SearchKeys(enrolledCtx, userID, 102, "order:*"); errors.Is(err, ErrMFAEnrollmentRequired) {
		t.Fatalf("RedisWorksheet.SearchKeys enrolled prod unexpectedly returned ErrMFAEnrollmentRequired")
	}
}
