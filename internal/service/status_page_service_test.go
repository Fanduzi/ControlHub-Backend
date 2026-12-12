package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type fakeStatusPageRepo struct {
	components       []model.StatusPageComponent
	createdComponent model.StatusPageComponent
	updatedComponent model.StatusPageComponent
	updates          []model.IncidentStatusUpdate
	createdUpdate    model.IncidentStatusUpdate
	updatedUpdate    model.IncidentStatusUpdate
	overview         model.StatusOverviewResponse
	err              error
}

func (f *fakeStatusPageRepo) ListStatusPageComponents(context.Context) ([]model.StatusPageComponent, error) {
	return f.components, f.err
}
func (f *fakeStatusPageRepo) CreateStatusPageComponentWithAudit(_ context.Context, actorID uint64, req model.StatusPageComponentCreateRequest) (model.StatusPageComponent, error) {
	if f.err != nil {
		return model.StatusPageComponent{}, f.err
	}
	f.createdComponent = model.StatusPageComponent{
		ID:              1,
		ResourceID:      req.ResourceID,
		DisplayName:     req.DisplayName,
		ComponentGroup:  *req.ComponentGroup,
		Description:     *req.Description,
		DisplayOrder:    *req.DisplayOrder,
		IsPublished:     *req.IsPublished,
		CreatedByUserID: actorID,
	}
	return f.createdComponent, nil
}
func (f *fakeStatusPageRepo) UpdateStatusPageComponentWithAudit(_ context.Context, _ uint64, id uint64, _ model.StatusPageComponentPatchRequest) (model.StatusPageComponent, error) {
	if f.err != nil {
		return model.StatusPageComponent{}, f.err
	}
	f.updatedComponent.ID = id
	return f.updatedComponent, nil
}
func (f *fakeStatusPageRepo) DeleteStatusPageComponentWithAudit(context.Context, uint64, uint64) error {
	return f.err
}
func (f *fakeStatusPageRepo) ListIncidentStatusUpdates(context.Context, uint64) ([]model.IncidentStatusUpdate, error) {
	return f.updates, f.err
}
func (f *fakeStatusPageRepo) CreateIncidentStatusUpdateWithAudit(_ context.Context, actor AuthenticatedUser, incidentID uint64, req model.IncidentStatusUpdateCreateRequest) (model.IncidentStatusUpdate, error) {
	if f.err != nil {
		return model.IncidentStatusUpdate{}, f.err
	}
	f.createdUpdate = model.IncidentStatusUpdate{
		ID:           10,
		IncidentID:   incidentID,
		StatusPhase:  req.StatusPhase,
		ImpactLevel:  req.ImpactLevel,
		Headline:     req.Headline,
		Message:      req.Message,
		IsPublished:  *req.IsPublished,
		AuthorUserID: actor.ID,
	}
	return f.createdUpdate, nil
}
func (f *fakeStatusPageRepo) UpdateIncidentStatusUpdateWithAudit(_ context.Context, _ AuthenticatedUser, incidentID, updateID uint64, _ model.IncidentStatusUpdatePatchRequest) (model.IncidentStatusUpdate, error) {
	if f.err != nil {
		return model.IncidentStatusUpdate{}, f.err
	}
	f.updatedUpdate.ID = updateID
	f.updatedUpdate.IncidentID = incidentID
	return f.updatedUpdate, nil
}
func (f *fakeStatusPageRepo) GetStatusOverview(context.Context) (model.StatusOverviewResponse, error) {
	return f.overview, f.err
}

func globalAdminUser() AuthenticatedUser {
	return AuthenticatedUser{
		ID:          1,
		Role:        "admin",
		AccessMode:  model.AccessModeGlobal,
		AccessScope: model.UnrestrictedAccessScope(),
	}
}

func TestStatusPageService_ValidationAndAuth(t *testing.T) {
	repo := &fakeStatusPageRepo{}
	svc := NewStatusPageService(repo)

	scopedAdmin := AuthenticatedUser{
		ID:          2,
		Role:        "admin",
		AccessMode:  model.AccessModeScoped,
		AccessScope: model.ScopedAccessScope([]model.AccessScopeRule{{}}),
	}
	editor := AuthenticatedUser{ID: 3, Role: "editor", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}
	viewer := AuthenticatedUser{ID: 4, Role: "viewer", AccessMode: model.AccessModeScoped, AccessScope: model.DenyAllAccessScope()}

	// Global admin enforcement on component CRUD.
	if _, err := svc.ListComponents(context.Background(), scopedAdmin); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("scoped admin ListComponents err = %v, want ErrQueryCredentialForbidden", err)
	}
	if _, err := svc.ListComponents(context.Background(), editor); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("editor ListComponents err = %v, want ErrQueryCredentialForbidden", err)
	}
	if _, err := svc.CreateComponent(context.Background(), globalAdminUser(), model.StatusPageComponentCreateRequest{
		ResourceID:  42,
		DisplayName: "<b>Checkout</b>",
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("HTML angle brackets in displayName must fail validation, got %v", err)
	}
	if _, err := svc.CreateComponent(context.Background(), globalAdminUser(), model.StatusPageComponentCreateRequest{
		ResourceID:  42,
		DisplayName: "Checkout\x00API",
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("control char in displayName must fail validation, got %v", err)
	}
	overlong := strings.Repeat("a", model.MaxStatusComponentDisplayNameRunes+1)
	if _, err := svc.CreateComponent(context.Background(), globalAdminUser(), model.StatusPageComponentCreateRequest{
		ResourceID:  42,
		DisplayName: overlong,
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("overlong displayName must fail validation, got %v", err)
	}

	// Valid component creation defaults group to Core Services and isPublished to true.
	created, err := svc.CreateComponent(context.Background(), globalAdminUser(), model.StatusPageComponentCreateRequest{
		ResourceID:  42,
		DisplayName: "Checkout API",
	})
	if err != nil {
		t.Fatalf("valid CreateComponent err = %v", err)
	}
	if created.ComponentGroup != model.DefaultStatusComponentGroup || !created.IsPublished {
		t.Fatalf("unexpected defaults: %+v", created)
	}

	// Empty PATCH rejected.
	if _, err := svc.UpdateComponent(context.Background(), globalAdminUser(), 1, model.StatusPageComponentPatchRequest{}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("empty component PATCH err = %v, want ErrValidationFailed", err)
	}

	// Viewer cannot author or edit stakeholder updates, but CAN read overview and updates.
	if _, err := svc.CreateIncidentUpdate(context.Background(), viewer, 5, model.IncidentStatusUpdateCreateRequest{
		StatusPhase: "investigating",
		ImpactLevel: "minor",
		Headline:    "Viewer attempt",
		Message:     "Not allowed",
	}); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("viewer CreateIncidentUpdate err = %v, want ErrQueryCredentialForbidden", err)
	}
	if _, err := svc.UpdateIncidentUpdate(context.Background(), viewer, 5, 1, model.IncidentStatusUpdatePatchRequest{}); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("viewer UpdateIncidentUpdate err = %v, want ErrQueryCredentialForbidden", err)
	}
	if _, err := svc.CreateIncidentUpdate(context.Background(), editor, 5, model.IncidentStatusUpdateCreateRequest{
		StatusPhase: "bogus",
		ImpactLevel: "minor",
		Headline:    "Bad phase",
		Message:     "Body",
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("invalid statusPhase err = %v, want ErrValidationFailed", err)
	}
	if _, err := svc.CreateIncidentUpdate(context.Background(), editor, 5, model.IncidentStatusUpdateCreateRequest{
		StatusPhase: "investigating",
		ImpactLevel: "major",
		Headline:    "Valid Headline",
		Message:     "<script>alert(1)</script>",
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("HTML in message err = %v, want ErrValidationFailed", err)
	}
	// Reject Unicode C1 control chars (\u0098), invisible format chars (\u200b),
	// and combining-mark-only strings (\u05af) which MySQL utf8mb4_0900_ai_ci
	// compares equal to '' (triggering CHECK constraint 3819 if unvalidated).
	for _, bad := range []string{"\u0098", "\u200b", "\u05af", "abc\u0098def"} {
		if _, err := svc.CreateIncidentUpdate(context.Background(), editor, 5, model.IncidentStatusUpdateCreateRequest{
			StatusPhase: "investigating",
			ImpactLevel: "none",
			Headline:    bad,
			Message:     "Body",
		}); !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("bad headline %q err = %v, want ErrValidationFailed", bad, err)
		}
	}
	if _, err := svc.CreateIncidentUpdate(context.Background(), editor, 5, model.IncidentStatusUpdateCreateRequest{
		StatusPhase: "investigating",
		ImpactLevel: "none",
		Headline:    "数据库主库切换完成",
		Message:     "\u05af!",
	}); err != nil {
		t.Fatalf("valid multilingual headline/message err = %v", err)
	}

	upd, err := svc.CreateIncidentUpdate(context.Background(), editor, 5, model.IncidentStatusUpdateCreateRequest{
		StatusPhase: "INVESTIGATING",
		ImpactLevel: "MAJOR",
		Headline:    "  Elevated latency  ",
		Message:     "Line 1\r\nLine 2",
	})
	if err != nil {
		t.Fatalf("valid CreateIncidentUpdate err = %v", err)
	}
	if upd.StatusPhase != "investigating" || upd.ImpactLevel != "major" || upd.Headline != "Elevated latency" || upd.Message != "Line 1\nLine 2" || !upd.IsPublished {
		t.Fatalf("unexpected normalized update: %+v", upd)
	}

	// Overview accessible to scoped viewer and initializes non-nil slices + operational default.
	repo.overview = model.StatusOverviewResponse{GeneratedAt: time.Now().UTC()}
	ov, err := svc.GetOverview(context.Background(), viewer)
	if err != nil {
		t.Fatalf("scoped viewer GetOverview err = %v", err)
	}
	if ov.OverallStatus != model.StatusPageStatusOperational || ov.Groups == nil || ov.ActiveIncidents == nil || ov.RecentIncidents == nil || ov.MaintenanceWindows == nil {
		t.Fatalf("unexpected overview defaults: %+v", ov)
	}
}
