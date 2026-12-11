package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type fakeRunbookRepoForMFA struct {
	detail  *model.RunbookDetail
	version *model.RunbookVersion
	verGets int
}

func (f *fakeRunbookRepoForMFA) ListRunbooks(context.Context, model.RunbookListQuery) ([]model.Runbook, int, error) {
	return nil, 0, nil
}
func (f *fakeRunbookRepoForMFA) GetRunbookDetail(context.Context, uint64) (*model.RunbookDetail, error) {
	return f.detail, nil
}
func (f *fakeRunbookRepoForMFA) GetRunbookVersion(context.Context, uint64, uint32) (*model.RunbookVersion, error) {
	f.verGets++
	return f.version, nil
}
func (f *fakeRunbookRepoForMFA) CreateRunbookWithAudit(context.Context, AuthenticatedUser, model.RunbookCreateRequest, bool, time.Time) (model.RunbookDetail, error) {
	return model.RunbookDetail{}, nil
}
func (f *fakeRunbookRepoForMFA) CreateRunbookVersionWithAudit(context.Context, AuthenticatedUser, uint64, model.RunbookVersionCreateRequest, time.Time) (model.RunbookVersion, error) {
	return model.RunbookVersion{}, nil
}
func (f *fakeRunbookRepoForMFA) PublishRunbookWithAudit(context.Context, AuthenticatedUser, uint64, *uint32, time.Time) (model.Runbook, error) {
	return model.Runbook{}, nil
}
func (f *fakeRunbookRepoForMFA) ArchiveRunbookWithAudit(context.Context, AuthenticatedUser, uint64, time.Time) (model.Runbook, error) {
	return model.Runbook{}, nil
}
func (f *fakeRunbookRepoForMFA) ListSuggestedRunbooksForIncident(context.Context, *string, string, int) ([]model.SuggestedRunbookSummary, error) {
	return nil, nil
}

type fakeRunbookTargetRepoForMFA struct {
	target *model.RunbookTargetRecord
	err    error
}

func (f *fakeRunbookTargetRepoForMFA) ListRunbookTargets(context.Context) ([]model.RunbookTarget, error) {
	return nil, nil
}
func (f *fakeRunbookTargetRepoForMFA) GetRunbookTargetByID(context.Context, uint64) (*model.RunbookTargetRecord, error) {
	return f.target, f.err
}
func (f *fakeRunbookTargetRepoForMFA) CreateRunbookTargetWithAudit(context.Context, uint64, model.RunbookTargetRecord, time.Time) (model.RunbookTarget, error) {
	return model.RunbookTarget{}, nil
}
func (f *fakeRunbookTargetRepoForMFA) UpdateRunbookTargetWithAudit(context.Context, uint64, model.RunbookTargetRecord, uint64, time.Time) (model.RunbookTarget, error) {
	return model.RunbookTarget{}, nil
}
func (f *fakeRunbookTargetRepoForMFA) DeleteRunbookTargetWithAudit(context.Context, uint64, uint64) error {
	return nil
}
func (f *fakeRunbookTargetRepoForMFA) RewrapRunbookTargetSecretsWithAudit(context.Context, string, uint64, func(string, string, string) (string, string, bool, error)) (model.QueryCredentialSecretRewrapResult, error) {
	return model.QueryCredentialSecretRewrapResult{}, nil
}

type fakeDryRunResourceLookup struct {
	summary *model.IncidentResourceSummary
}

func (f *fakeDryRunResourceLookup) GetIncidentResourceSummary(context.Context, uint64) (*model.IncidentResourceSummary, error) {
	return f.summary, nil
}

func TestRunbookDryRunPersonalMFAFailClosedRegressions(t *testing.T) {
	unenrolledCtx := WithPersonalMachineCaller(
		WithActorMFAState(context.Background(), false, true),
		42, 77,
	)
	stgEnvID := uint64(2)
	prodEnvID := uint64(1)
	stgTier := model.EnvironmentTierStaging
	prodTier := model.EnvironmentTierProduction
	pubVer := uint32(1)
	targetID := uint64(55)
	stgResID := uint64(101)

	t.Run("global runbook with staging resourceId fails closed before version/schema lookup", func(t *testing.T) {
		repo := &fakeRunbookRepoForMFA{
			detail: &model.RunbookDetail{
				Runbook: model.Runbook{
					ID: 10, Slug: "global-sop", IsGlobal: true, LatestVersion: 1, PublishedVersion: &pubVer,
				},
			},
			version: &model.RunbookVersion{
				ID: 1, RunbookID: 10, Version: 1, ActionKind: model.RunbookActionSOPOnly,
			},
		}
		resLookup := &fakeDryRunResourceLookup{
			summary: &model.IncidentResourceSummary{ID: stgResID, EnvironmentID: stgEnvID, EnvironmentTier: stgTier},
		}
		svc := NewRunbookService(repo, nil, nil, resLookup, nil, fixedServiceClock{now: time.Now().UTC()})
		_, err := svc.DryRun(unenrolledCtx, 10, model.RunbookDryRunRequest{ResourceID: &stgResID})
		if !errors.Is(err, ErrMFAEnrollmentRequired) {
			t.Fatalf("global dry-run err = %v, want ErrMFAEnrollmentRequired", err)
		}
		if repo.verGets != 0 {
			t.Fatalf("GetRunbookVersion called %d times, want 0 (must fail closed before version/param oracle)", repo.verGets)
		}
	})

	t.Run("production runbook with missing required params returns ErrMFAEnrollmentRequired not validation error", func(t *testing.T) {
		repo := &fakeRunbookRepoForMFA{
			detail: &model.RunbookDetail{
				Runbook: model.Runbook{
					ID: 11, Slug: "prod-restart", ScopeEnvironmentID: &prodEnvID, EnvironmentTier: &prodTier,
					LatestVersion: 1, PublishedVersion: &pubVer,
				},
			},
			version: &model.RunbookVersion{
				ID: 2, RunbookID: 11, Version: 1, ActionKind: model.RunbookActionSOPOnly,
				ParametersSchema: []model.RunbookParamSchema{{Name: "reason", Format: model.RunbookParamFormatPlainText, Required: true}},
			},
		}
		svc := NewRunbookService(repo, nil, nil, nil, nil, fixedServiceClock{now: time.Now().UTC()})
		_, err := svc.DryRun(unenrolledCtx, 11, model.RunbookDryRunRequest{})
		if !errors.Is(err, ErrMFAEnrollmentRequired) {
			t.Fatalf("prod dry-run missing params err = %v, want ErrMFAEnrollmentRequired", err)
		}
		if repo.verGets != 0 {
			t.Fatalf("GetRunbookVersion called %d times, want 0 (no param schema oracle)", repo.verGets)
		}
	})

	t.Run("staging runbook with unresolved bound target fails closed", func(t *testing.T) {
		repo := &fakeRunbookRepoForMFA{
			detail: &model.RunbookDetail{
				Runbook: model.Runbook{
					ID: 12, Slug: "stg-wh", ScopeEnvironmentID: &stgEnvID, EnvironmentTier: &stgTier,
					LatestVersion: 1, PublishedVersion: &pubVer,
				},
			},
			version: &model.RunbookVersion{
				ID: 3, RunbookID: 12, Version: 1, ActionKind: model.RunbookActionSOPOnly, TargetID: &targetID,
			},
		}
		targetRepo := &fakeRunbookTargetRepoForMFA{target: nil, err: errors.New("target temporarily unavailable")}
		svc := NewRunbookService(repo, targetRepo, nil, nil, nil, fixedServiceClock{now: time.Now().UTC()})
		_, err := svc.DryRun(unenrolledCtx, 12, model.RunbookDryRunRequest{})
		if !errors.Is(err, ErrMFAEnrollmentRequired) {
			t.Fatalf("staging dry-run unresolved target err = %v, want ErrMFAEnrollmentRequired", err)
		}
	})
}
