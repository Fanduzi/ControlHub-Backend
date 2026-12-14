package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
)

func TestGitOpsSQLPathAndPrefixValidation(t *testing.T) {
	p, err := model.ValidateGitOpsSQLPrefix("migrations/orders")
	if err != nil || p != "migrations/orders/" {
		t.Fatalf("ValidateGitOpsSQLPrefix = (%q, %v), want (migrations/orders/, nil)", p, err)
	}
	for _, bad := range []string{"", "/abs/path", "../escape", "migrations/../secret", `migrations\win`} {
		if _, err := model.ValidateGitOpsSQLPrefix(bad); err == nil {
			t.Fatalf("expected prefix %q to fail validation", bad)
		}
	}

	okPath, err := model.ValidateGitOpsSQLFilePath("migrations/orders/2026_01.sql", p)
	if err != nil || okPath != "migrations/orders/2026_01.sql" {
		t.Fatalf("ValidateGitOpsSQLFilePath = (%q, %v)", okPath, err)
	}
	for _, bad := range []string{
		"migrations/orders/../../etc/passwd.sql",
		"other/001.sql",
		"migrations/orders/readme.md",
		"/migrations/orders/001.sql",
		"migrations/orders//001.sql",
	} {
		if _, err := model.ValidateGitOpsSQLFilePath(bad, p); err == nil {
			t.Fatalf("expected file path %q to fail validation", bad)
		}
	}
}

func TestComputeStagePlansDigestDeterministic(t *testing.T) {
	p1, pl1 := uint64(10), uint64(20)
	p2, pl2 := uint64(11), uint64(21)
	targets := []model.SQLRolloutRunTargetView{
		{TargetOrdinal: 1, ChangeRequestID: 100, LatestPrecheckID: &p1, LatestPlanID: &pl1, LatestPlanSHA256: strings.Repeat("a", 64)},
		{TargetOrdinal: 2, ChangeRequestID: 101, LatestPrecheckID: &p2, LatestPlanID: &pl2, LatestPlanSHA256: strings.Repeat("b", 64)},
	}
	d1 := ComputeStagePlansDigest(targets)
	d2 := ComputeStagePlansDigest(targets)
	if len(d1) != 64 || d1 != d2 {
		t.Fatalf("digest not deterministic: d1=%q d2=%q", d1, d2)
	}
	targets[1].LatestPlanID = nil
	if got := ComputeStagePlansDigest(targets); got != "" {
		t.Fatalf("expected empty digest when a target lacks compiled plan, got %q", got)
	}
}

type fakeGitOpsRepo struct {
	rec            *model.GitOpsSQLIntegrationRecord
	ingested       bool
	writebackState string
}

func (f *fakeGitOpsRepo) ListGitOpsSQLIntegrations(context.Context) ([]model.GitOpsSQLIntegration, error) {
	return nil, nil
}
func (f *fakeGitOpsRepo) GetGitOpsSQLIntegrationByID(context.Context, uint64) (*model.GitOpsSQLIntegrationRecord, error) {
	return f.rec, nil
}
func (f *fakeGitOpsRepo) GetGitOpsSQLIntegrationByKey(_ context.Context, key string) (*model.GitOpsSQLIntegrationRecord, error) {
	if f.rec == nil || f.rec.IntegrationKey != key {
		return nil, ErrGitOpsIntegrationNotFound
	}
	return f.rec, nil
}
func (f *fakeGitOpsRepo) CreateGitOpsSQLIntegrationWithAudit(context.Context, uint64, model.GitOpsSQLIntegrationRecord, time.Time) (model.GitOpsSQLIntegration, error) {
	return model.GitOpsSQLIntegration{}, nil
}
func (f *fakeGitOpsRepo) UpdateGitOpsSQLIntegrationWithAudit(context.Context, uint64, uint64, model.GitOpsSQLIntegrationUpdateRequest, *string, *string, time.Time) (model.GitOpsSQLIntegration, error) {
	return model.GitOpsSQLIntegration{}, nil
}
func (f *fakeGitOpsRepo) RotateGitOpsSQLSecretWithAudit(context.Context, uint64, uint64, uint32, string, string, string, time.Time) (model.GitOpsSQLIntegration, error) {
	return model.GitOpsSQLIntegration{}, nil
}
func (f *fakeGitOpsRepo) DeleteGitOpsSQLIntegrationWithAudit(context.Context, uint64, uint64) error {
	return nil
}
func (f *fakeGitOpsRepo) RewrapGitOpsSQLSecretsWithAudit(context.Context, string, uint64, func(GitOpsSQLRewrapRow) (string, string, string, string, bool, error)) (model.QueryCredentialSecretRewrapResult, error) {
	return model.QueryCredentialSecretRewrapResult{}, nil
}
func (f *fakeGitOpsRepo) IngestGitOpsWebhookTx(_ context.Context, in GitOpsSQLIngestInput) (model.GitOpsSQLRevision, bool, error) {
	f.ingested = true
	return model.GitOpsSQLRevision{
		ID: 42, RevisionKey: "GSR-000042", IntegrationID: in.Integration.ID, OwningTeamID: in.Integration.DefaultTeamID,
		Status: model.GitOpsSQLRevisionPendingAdoption, SQLSHA256: in.SQLSHA256, LintSummary: in.LintSummary,
		StatusWritebackState: model.GitOpsStatusWritebackSkipped,
	}, false, nil
}
func (f *fakeGitOpsRepo) UpdateGitOpsRevisionWritebackState(_ context.Context, _ uint64, state string) error {
	f.writebackState = state
	return nil
}
func (f *fakeGitOpsRepo) ListGitOpsSQLRevisions(context.Context, string, uint64, int) ([]model.GitOpsSQLRevision, error) {
	return nil, nil
}
func (f *fakeGitOpsRepo) GetGitOpsSQLRevisionByID(context.Context, uint64) (*model.GitOpsSQLRevision, error) {
	return nil, ErrGitOpsRevisionNotFound
}
func (f *fakeGitOpsRepo) RejectGitOpsSQLRevisionWithAudit(context.Context, uint64, uint64) (model.GitOpsSQLRevision, error) {
	return model.GitOpsSQLRevision{}, nil
}
func (f *fakeGitOpsRepo) AdoptGitOpsSQLRevisionTx(context.Context, GitOpsSQLAdoptInput) (model.SQLRolloutRun, error) {
	return model.SQLRolloutRun{}, nil
}

func TestGitOpsWebhookAuthAndDigestVerification(t *testing.T) {
	kr, err := credvault.NewKeyring("k1", []byte("0123456789abcdef0123456789ABCDEF"), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	const (
		intKey = "chgo_unit_test_key"
		secret = "chgo_sec_unit_test_secret_0123456789"
	)
	ct, _, err := kr.Encrypt(GitOpsSQLSecretAAD(intKey), secret)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	repo := &fakeGitOpsRepo{
		rec: &model.GitOpsSQLIntegrationRecord{
			GitOpsSQLIntegration: model.GitOpsSQLIntegration{
				ID: 1, IntegrationKey: intKey, Provider: model.GitOpsSQLProviderGitHubActions,
				RepoFullName: "acme/orders", SQLPathPrefix: "migrations/", DefaultTeamID: 1, Enabled: true,
			},
			SecretCiphertext: ct,
		},
	}
	svc := NewGitOpsSQLService(repo, nil, kr, nil, fixedTestClock{now: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)})

	body := []byte(`{"repoFullName":"acme/orders","branch":"feat/col","commitSha":"` + strings.Repeat("a", 40) + `","filePath":"migrations/001.sql","sqlDialect":"mysql","sql":"ALTER TABLE orders ADD COLUMN note VARCHAR(32) NULL"}`)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	goodSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	// Non-ASCII integration key must fail closed with uniform ErrGitOpsWebhookUnauthorized before DB query.
	if _, err := svc.ProcessWebhook(context.Background(), "10.0.0.1", "chgo_\xef\xbf\xbd\u4e2d", GitOpsSQLWebhookHeaders{
		DeliveryID: "del-non-ascii", GitHubSignature: goodSig,
	}, body); !errors.Is(err, ErrGitOpsWebhookUnauthorized) {
		t.Fatalf("non-ascii key err = %v, want ErrGitOpsWebhookUnauthorized", err)
	}

	// Bad signature rejected with uniform unauthorized error.
	if _, err := svc.ProcessWebhook(context.Background(), "10.0.0.1", intKey, GitOpsSQLWebhookHeaders{
		DeliveryID: "del-1", GitHubSignature: "sha256=" + strings.Repeat("0", 64),
	}, body); !errors.Is(err, ErrGitOpsWebhookUnauthorized) {
		t.Fatalf("bad sig err = %v, want ErrGitOpsWebhookUnauthorized", err)
	}

	// Valid signature succeeds and computes deterministic SQL SHA-256.
	res, err := svc.ProcessWebhook(context.Background(), "10.0.0.1", intKey, GitOpsSQLWebhookHeaders{
		DeliveryID: "del-1", GitHubSignature: goodSig,
	}, body)
	if err != nil {
		t.Fatalf("valid webhook err = %v", err)
	}
	if !repo.ingested || res.RevisionKey != "GSR-000042" || len(res.SQLSHA256) != 64 {
		t.Fatalf("unexpected receipt: %+v", res)
	}

	// Mismatched caller-supplied sqlSha256 is rejected with ErrValidationFailed.
	badDigestBody := []byte(`{"repoFullName":"acme/orders","branch":"feat/col","commitSha":"` + strings.Repeat("a", 40) + `","filePath":"migrations/001.sql","sqlDialect":"mysql","sql":"ALTER TABLE orders ADD COLUMN note VARCHAR(32) NULL","sqlSha256":"` + strings.Repeat("f", 64) + `"}`)
	mac2 := hmac.New(sha256.New, []byte(secret))
	_, _ = mac2.Write(badDigestBody)
	if _, err := svc.ProcessWebhook(context.Background(), "10.0.0.1", intKey, GitOpsSQLWebhookHeaders{
		DeliveryID: "del-2", GitHubSignature: "sha256=" + hex.EncodeToString(mac2.Sum(nil)),
	}, badDigestBody); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("mismatched sqlSha256 err = %v, want ErrValidationFailed", err)
	}
}

type fakeRolloutRepo struct {
	run             model.SQLRolloutRun
	canaryConfirmed bool
}

func (f *fakeRolloutRepo) ListPipelines(context.Context, uint64) ([]model.SQLRolloutPipeline, error) {
	return nil, nil
}
func (f *fakeRolloutRepo) GetPipelineByID(context.Context, uint64) (*model.SQLRolloutPipeline, error) {
	return nil, ErrSQLRolloutPipelineNotFound
}
func (f *fakeRolloutRepo) CreatePipelineWithAudit(context.Context, AuthenticatedUser, model.SQLRolloutPipelineCreateRequest, time.Time) (model.SQLRolloutPipeline, error) {
	return model.SQLRolloutPipeline{}, nil
}
func (f *fakeRolloutRepo) UpdatePipelineWithAudit(context.Context, AuthenticatedUser, uint64, model.SQLRolloutPipelineUpdateRequest, time.Time) (model.SQLRolloutPipeline, error) {
	return model.SQLRolloutPipeline{}, nil
}
func (f *fakeRolloutRepo) DeletePipelineWithAudit(context.Context, AuthenticatedUser, uint64) error {
	return nil
}
func (f *fakeRolloutRepo) ListRuns(context.Context, string, uint64, int) ([]model.SQLRolloutRun, error) {
	return nil, nil
}
func (f *fakeRolloutRepo) GetRunDetail(context.Context, uint64) (*model.SQLRolloutRun, error) {
	cp := f.run
	return &cp, nil
}
func (f *fakeRolloutRepo) CreateRunWithChildrenTx(context.Context, AuthenticatedUser, model.SQLRolloutCreateRequest, string, time.Time) (model.SQLRolloutRun, error) {
	return f.run, nil
}
func (f *fakeRolloutRepo) SubmitStageTx(context.Context, AuthenticatedUser, uint64, uint32, time.Time) (model.SQLRolloutRun, error) {
	return f.run, nil
}
func (f *fakeRolloutRepo) ApproveStageTx(context.Context, AuthenticatedUser, uint64, uint32, model.SQLRolloutStageApproveRequest, time.Time) (model.SQLRolloutRun, error) {
	return f.run, nil
}
func (f *fakeRolloutRepo) ConfirmStageCanaryTx(context.Context, AuthenticatedUser, uint64, uint32, string, time.Time) error {
	f.canaryConfirmed = true
	return nil
}
func (f *fakeRolloutRepo) PauseRunTx(context.Context, AuthenticatedUser, uint64, string, time.Time) (model.SQLRolloutRun, error) {
	return f.run, nil
}
func (f *fakeRolloutRepo) ResumeRunTx(context.Context, AuthenticatedUser, uint64, time.Time) (model.SQLRolloutRun, error) {
	return f.run, nil
}
func (f *fakeRolloutRepo) CancelRunTx(context.Context, AuthenticatedUser, uint64, time.Time) (model.SQLRolloutRun, error) {
	return f.run, nil
}

type spyExecAdmitter struct {
	admitted []uint64
}

func (s *spyExecAdmitter) AdmitExecution(_ context.Context, _ AuthenticatedUser, changeID uint64, _ model.ChangeSQLExecutionAdmitRequest) (model.ChangeSQLExecution, error) {
	s.admitted = append(s.admitted, changeID)
	return model.ChangeSQLExecution{ID: 99, ChangeRequestID: changeID, Status: model.SQLExecStatusQueued}, nil
}

func TestSQLRolloutServiceExecuteStageGuards(t *testing.T) {
	prodTier := model.EnvironmentTierProduction
	p1, pl1 := uint64(1), uint64(11)
	p2, pl2 := uint64(2), uint64(12)
	targets := []model.SQLRolloutRunTargetView{
		{
			TargetOrdinal: 1, TargetResourceID: 10, EnvironmentTier: &prodTier, ChangeRequestID: 1001,
			ChangeStatus: model.ChangeStatusCompleted, LatestPrecheckID: &p1, LatestPlanID: &pl1,
			LatestPlanSHA256: strings.Repeat("a", 64), ExecutionStatus: model.SQLExecStatusSucceeded,
		},
		{
			TargetOrdinal: 2, TargetResourceID: 11, EnvironmentTier: &prodTier, ChangeRequestID: 1002,
			ChangeStatus: model.ChangeStatusApproved, LatestPrecheckID: &p2, LatestPlanID: &pl2,
			LatestPlanSHA256: strings.Repeat("b", 64),
		},
	}
	digest := ComputeStagePlansDigest(targets)
	repo := &fakeRolloutRepo{
		run: model.SQLRolloutRun{
			ID: 5, Status: model.SQLRolloutStatusInProgress, CurrentStageOrdinal: 1, StageCount: 1,
			Stages: []model.SQLRolloutStageView{{
				StageOrdinal: 1, StageName: "prod", StageMode: model.SQLRolloutStageModeCanaryThenRest,
				TouchesProduction: true, AllCompiled: true, AllApproved: true, AwaitingCanaryConfirm: true,
				StagePlansDigestSHA256: digest, Targets: targets,
			}},
		},
	}
	admitter := &spyExecAdmitter{}
	svc := NewSQLRolloutService(repo, nil, admitter, fixedTestClock{now: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)})
	actor := AuthenticatedUser{ID: 7, Role: "editor"}

	// 1. Stale stage digest refused.
	if _, err := svc.ExecuteStage(context.Background(), actor, 5, 1, model.SQLRolloutStageExecuteRequest{
		ExpectedStagePlansDigestSHA256: strings.Repeat("f", 64), TOTPCode: "123456", ConfirmCanary: true,
	}); !errors.Is(err, ErrSQLRolloutStageDigestStale) {
		t.Fatalf("stale digest err = %v, want ErrSQLRolloutStageDigestStale", err)
	}

	// 2. Missing canary confirmation refused before admitting target #2.
	if _, err := svc.ExecuteStage(context.Background(), actor, 5, 1, model.SQLRolloutStageExecuteRequest{
		ExpectedStagePlansDigestSHA256: digest, TOTPCode: "123456", ConfirmCanary: false,
	}); !errors.Is(err, ErrSQLRolloutStageGateBlocked) {
		t.Fatalf("missing canary confirm err = %v, want ErrSQLRolloutStageGateBlocked", err)
	}

	// 3. Missing production TOTP refused before admitting target #2.
	if _, err := svc.ExecuteStage(context.Background(), actor, 5, 1, model.SQLRolloutStageExecuteRequest{
		ExpectedStagePlansDigestSHA256: digest, ConfirmCanary: true,
	}); !errors.Is(err, ErrSQLExecStepUpRequired) {
		t.Fatalf("missing prod TOTP err = %v, want ErrSQLExecStepUpRequired", err)
	}

	// 4. ConfirmCanary + fresh TOTP admits ONLY target #2 (change 1002).
	res, err := svc.ExecuteStage(context.Background(), actor, 5, 1, model.SQLRolloutStageExecuteRequest{
		ExpectedStagePlansDigestSHA256: digest, TOTPCode: "123456", ConfirmCanary: true,
	})
	if err != nil {
		t.Fatalf("valid ExecuteStage err = %v", err)
	}
	if !repo.canaryConfirmed || res.ChangeRequestID != 1002 || len(admitter.admitted) != 1 || admitter.admitted[0] != 1002 {
		t.Fatalf("unexpected execute result: res=%+v admitted=%v canaryConfirmed=%v", res, admitter.admitted, repo.canaryConfirmed)
	}
}
