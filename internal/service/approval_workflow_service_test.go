package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type fakeApprovalWorkflowRepo struct {
	teamsExist bool
	created    *model.ApprovalWorkflowPolicy
	policies   []model.ApprovalWorkflowPolicy
}

func (f *fakeApprovalWorkflowRepo) ListApprovalWorkflowPolicies(context.Context, string) ([]model.ApprovalWorkflowPolicy, error) {
	return f.policies, nil
}
func (f *fakeApprovalWorkflowRepo) GetApprovalWorkflowPolicyByID(context.Context, uint64) (model.ApprovalWorkflowPolicy, error) {
	if f.created != nil {
		return *f.created, nil
	}
	return model.ApprovalWorkflowPolicy{}, ErrApprovalWorkflowPolicyNotFound
}
func (f *fakeApprovalWorkflowRepo) CreateApprovalWorkflowPolicyWithAudit(_ context.Context, actor AuthenticatedUser, policy model.ApprovalWorkflowPolicy, now time.Time) (model.ApprovalWorkflowPolicy, error) {
	policy.ID = 1
	policy.Version = 1
	policy.CreatedByUserID = &actor.ID
	policy.CreatedAt = now
	policy.UpdatedAt = now
	f.created = &policy
	return policy, nil
}
func (f *fakeApprovalWorkflowRepo) UpdateApprovalWorkflowPolicyWithAudit(_ context.Context, actor AuthenticatedUser, id uint64, policy model.ApprovalWorkflowPolicy, _ *uint64, now time.Time) (model.ApprovalWorkflowPolicy, error) {
	policy.ID = id
	policy.Version = 2
	policy.UpdatedByUserID = &actor.ID
	policy.UpdatedAt = now
	f.created = &policy
	return policy, nil
}
func (f *fakeApprovalWorkflowRepo) DeleteApprovalWorkflowPolicyWithAudit(context.Context, AuthenticatedUser, uint64) error {
	return nil
}
func (f *fakeApprovalWorkflowRepo) ActiveTeamsExist(context.Context, []uint64) (bool, error) {
	return f.teamsExist, nil
}

func TestApprovalWorkflowService_ValidationAndAutoApproveSafety(t *testing.T) {
	now := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	repo := &fakeApprovalWorkflowRepo{teamsExist: true}
	svc := NewApprovalWorkflowService(repo, fixedPreflightClock{now: now})
	admin := AuthenticatedUser{ID: 1, Role: "admin"}
	editor := AuthenticatedUser{ID: 2, Role: "editor"}

	// Non-admin forbidden.
	if _, err := svc.List(context.Background(), editor, ""); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("editor List err = %v, want ErrQueryCredentialForbidden", err)
	}

	prod := model.EnvironmentTierProduction
	stg := model.EnvironmentTierStaging
	med := model.ChangeRiskMedium
	low := model.ChangeRiskLow
	teamID := uint64(3)

	// Unsafe autoApprove combinations MUST fail validation.
	unsafeAutoCases := []struct {
		name string
		req  model.ApprovalWorkflowPolicyUpsertRequest
	}{
		{"prod autoApprove", model.ApprovalWorkflowPolicyUpsertRequest{Name: "bad1", TicketKind: model.ApprovalTicketKindChangeRequest, EnvironmentTier: &prod, AutoApprove: true}},
		{"global autoApprove", model.ApprovalWorkflowPolicyUpsertRequest{Name: "bad2", TicketKind: model.ApprovalTicketKindChangeRequest, AutoApprove: true}},
		{"critical SQL autoApprove", model.ApprovalWorkflowPolicyUpsertRequest{Name: "bad3", TicketKind: model.ApprovalTicketKindChangeRequest, EnvironmentTier: &stg, RequireCriticalSQL: true, AutoApprove: true}},
		{"PII autoApprove", model.ApprovalWorkflowPolicyUpsertRequest{Name: "bad4", TicketKind: model.ApprovalTicketKindDataExport, EnvironmentTier: &stg, RequirePII: true, AutoApprove: true}},
		{"medium risk autoApprove", model.ApprovalWorkflowPolicyUpsertRequest{Name: "bad5", TicketKind: model.ApprovalTicketKindChangeRequest, EnvironmentTier: &stg, MinRiskLevel: &med, AutoApprove: true}},
		{"autoApprove with stages", model.ApprovalWorkflowPolicyUpsertRequest{Name: "bad6", TicketKind: model.ApprovalTicketKindChangeRequest, EnvironmentTier: &stg, AutoApprove: true, Stages: []model.ApprovalWorkflowStageConfig{{StageOrder: 1, Label: "L", ApproverKind: model.ApprovalApproverKindAdmin}}}},
	}
	for _, tc := range unsafeAutoCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := svc.Create(context.Background(), admin, tc.req); !errors.Is(err, ErrValidationFailed) {
				t.Fatalf("Create(%s) err = %v, want ErrValidationFailed", tc.name, err)
			}
		})
	}

	// Safe non-prod low-risk autoApprove succeeds.
	autoPol, err := svc.Create(context.Background(), admin, model.ApprovalWorkflowPolicyUpsertRequest{
		Name: "Staging Low Auto", TicketKind: model.ApprovalTicketKindChangeRequest, EnvironmentTier: &stg, MinRiskLevel: &low, AutoApprove: true,
	})
	if err != nil || !autoPol.AutoApprove || len(autoPol.Stages) != 0 {
		t.Fatalf("safe autoApprove create failed: %+v err=%v", autoPol, err)
	}

	// Missing team returns ErrTeamNotFound.
	repo.teamsExist = false
	if _, err := svc.Create(context.Background(), admin, model.ApprovalWorkflowPolicyUpsertRequest{
		Name: "Team Lead Stage", TicketKind: model.ApprovalTicketKindChangeRequest,
		Stages: []model.ApprovalWorkflowStageConfig{{StageOrder: 1, Label: "Lead", ApproverKind: model.ApprovalApproverKindTeamLead, ApproverTeamID: &teamID}},
	}); !errors.Is(err, ErrTeamNotFound) {
		t.Fatalf("missing team err = %v, want ErrTeamNotFound", err)
	}

	// Valid 2-stage policy succeeds.
	repo.teamsExist = true
	twoStage, err := svc.Create(context.Background(), admin, model.ApprovalWorkflowPolicyUpsertRequest{
		Name: "Two-Stage Prod DDL", TicketKind: model.ApprovalTicketKindChangeRequest, EnvironmentTier: &prod,
		Stages: []model.ApprovalWorkflowStageConfig{
			{StageOrder: 1, Label: "Team Lead", ApproverKind: model.ApprovalApproverKindTeamLead, ApproverTeamID: &teamID, AllowAdminFallback: true, RequireDistinctApprover: true},
			{StageOrder: 2, Label: "DBA Admin", ApproverKind: model.ApprovalApproverKindAdmin, AllowAdminFallback: true, RequireDistinctApprover: true},
		},
	})
	if err != nil || len(twoStage.Stages) != 2 {
		t.Fatalf("twoStage create failed: %+v err=%v", twoStage, err)
	}
}

func TestApprovalWorkflowPolicy_CanAutoApproveSafelyFailClosed(t *testing.T) {
	stg := model.EnvironmentTierStaging
	prod := model.EnvironmentTierProduction
	low := model.ChangeRiskLow
	med := model.ChangeRiskMedium

	pol := model.ApprovalWorkflowPolicy{
		TicketKind: model.ApprovalTicketKindChangeRequest, Enabled: true, EnvironmentTier: &stg, MinRiskLevel: &low, AutoApprove: true,
	}

	// Safe staging low-risk human manual/sql change -> true.
	if !pol.CanAutoApproveSafely(model.ApprovalWorkflowMatchInput{
		TicketKind: model.ApprovalTicketKindChangeRequest, EnvironmentTier: &stg, RiskLevel: low,
	}) {
		t.Fatal("expected safe staging low-risk human change to allow auto-approve")
	}
	// Agent-origin, prod, nil tier, medium risk, critical SQL, PII -> ALL false.
	blocked := []model.ApprovalWorkflowMatchInput{
		{TicketKind: model.ApprovalTicketKindChangeRequest, EnvironmentTier: &stg, RiskLevel: low, IsAgentOrigin: true},
		{TicketKind: model.ApprovalTicketKindChangeRequest, EnvironmentTier: &prod, RiskLevel: low},
		{TicketKind: model.ApprovalTicketKindChangeRequest, EnvironmentTier: nil, RiskLevel: low},
		{TicketKind: model.ApprovalTicketKindChangeRequest, EnvironmentTier: &stg, RiskLevel: med},
		{TicketKind: model.ApprovalTicketKindChangeRequest, EnvironmentTier: &stg, RiskLevel: low, HasCriticalSQL: true},
		{TicketKind: model.ApprovalTicketKindChangeRequest, EnvironmentTier: &stg, RiskLevel: low, HasPII: true},
	}
	for i, in := range blocked {
		if pol.CanAutoApproveSafely(in) {
			t.Fatalf("case %d must NOT allow auto-approve: %+v", i, in)
		}
	}
}
