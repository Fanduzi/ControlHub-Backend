package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/fan/controlhub/internal/model"
)

// Controlled domain errors for the authenticated internal status page and
// curated stakeholder incident updates (W2-P0-1, W2-P0-2).
var (
	ErrStatusComponentNotFound = errors.New("status page component not found")
	ErrStatusComponentConflict = errors.New("status page component already exists for resource")
	ErrStatusUpdateNotFound    = errors.New("incident status update not found")
)

// StatusPageRepository is the consumer-owned persistence contract for admin
// status page components, curated stakeholder incident updates, and the
// authenticated company status overview (ADR-8).
type StatusPageRepository interface {
	ListStatusPageComponents(ctx context.Context) ([]model.StatusPageComponent, error)
	CreateStatusPageComponentWithAudit(ctx context.Context, actorUserID uint64, req model.StatusPageComponentCreateRequest) (model.StatusPageComponent, error)
	UpdateStatusPageComponentWithAudit(ctx context.Context, actorUserID, id uint64, req model.StatusPageComponentPatchRequest) (model.StatusPageComponent, error)
	DeleteStatusPageComponentWithAudit(ctx context.Context, actorUserID, id uint64) error

	ListIncidentStatusUpdates(ctx context.Context, incidentID uint64) ([]model.IncidentStatusUpdate, error)
	CreateIncidentStatusUpdateWithAudit(ctx context.Context, actor AuthenticatedUser, incidentID uint64, req model.IncidentStatusUpdateCreateRequest) (model.IncidentStatusUpdate, error)
	UpdateIncidentStatusUpdateWithAudit(ctx context.Context, actor AuthenticatedUser, incidentID, updateID uint64, req model.IncidentStatusUpdatePatchRequest) (model.IncidentStatusUpdate, error)

	GetStatusOverview(ctx context.Context) (model.StatusOverviewResponse, error)
}

// StatusPageService coordinates admin curation of published status page
// components, scoped operator stakeholder updates on incidents, and the
// strictly redacted company-wide status overview (ADR-8).
type StatusPageService struct {
	repo StatusPageRepository
}

// NewStatusPageService constructs a StatusPageService.
func NewStatusPageService(repo StatusPageRepository) *StatusPageService {
	return &StatusPageService{repo: repo}
}

func requireGlobalAdminStatusPageActor(ctx context.Context, actor AuthenticatedUser) error {
	if err := requireGlobalAdminActor(actor); err != nil {
		return err
	}
	if scope, ok := model.AccessScopeFromContext(ctx); ok && scope.IsRestricted() {
		return ErrQueryCredentialForbidden
	}
	return nil
}

// IsGlobalAdminStatusPageActor reports whether actor is an unrestricted global
// administrator eligible for workspace-wide status page curation and publishing
// uncorrelated (resource_id IS NULL) incident status updates (Security P0-1).
func IsGlobalAdminStatusPageActor(ctx context.Context, actor AuthenticatedUser) bool {
	return requireGlobalAdminStatusPageActor(ctx, actor) == nil
}

// ListComponents returns all curated status page components (global admin only).
func (s *StatusPageService) ListComponents(ctx context.Context, actor AuthenticatedUser) (model.StatusPageComponentListResponse, error) {
	if err := requireGlobalAdminStatusPageActor(ctx, actor); err != nil {
		return model.StatusPageComponentListResponse{}, err
	}
	items, err := s.repo.ListStatusPageComponents(ctx)
	if err != nil {
		return model.StatusPageComponentListResponse{}, err
	}
	if items == nil {
		items = []model.StatusPageComponent{}
	}
	return model.StatusPageComponentListResponse{Items: items}, nil
}

// CreateComponent creates a new opt-in status page component bound to an active
// non-archived service CI (global admin only, atomically audited).
func (s *StatusPageService) CreateComponent(ctx context.Context, actor AuthenticatedUser, req model.StatusPageComponentCreateRequest) (model.StatusPageComponent, error) {
	if err := requireGlobalAdminStatusPageActor(ctx, actor); err != nil {
		return model.StatusPageComponent{}, err
	}
	if req.ResourceID == 0 {
		return model.StatusPageComponent{}, fmt.Errorf("%w: resourceId must be positive", ErrValidationFailed)
	}
	displayName, err := model.ValidateStatusPlainText("displayName", req.DisplayName, 1, model.MaxStatusComponentDisplayNameRunes, false)
	if err != nil {
		return model.StatusPageComponent{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	req.DisplayName = displayName

	group := model.DefaultStatusComponentGroup
	if req.ComponentGroup != nil {
		validatedGroup, gErr := model.ValidateStatusPlainText("componentGroup", *req.ComponentGroup, 1, model.MaxStatusComponentGroupRunes, false)
		if gErr != nil {
			return model.StatusPageComponent{}, fmt.Errorf("%w: %v", ErrValidationFailed, gErr)
		}
		group = validatedGroup
	}
	req.ComponentGroup = &group

	desc := ""
	if req.Description != nil {
		validatedDesc, dErr := model.ValidateStatusPlainText("description", *req.Description, 0, model.MaxStatusComponentDescriptionRunes, true)
		if dErr != nil {
			return model.StatusPageComponent{}, fmt.Errorf("%w: %v", ErrValidationFailed, dErr)
		}
		desc = validatedDesc
	}
	req.Description = &desc

	order := 0
	if req.DisplayOrder != nil {
		if *req.DisplayOrder < model.MinStatusComponentDisplayOrder || *req.DisplayOrder > model.MaxStatusComponentDisplayOrder {
			return model.StatusPageComponent{}, fmt.Errorf("%w: displayOrder must be between %d and %d", ErrValidationFailed, model.MinStatusComponentDisplayOrder, model.MaxStatusComponentDisplayOrder)
		}
		order = *req.DisplayOrder
	}
	req.DisplayOrder = &order

	published := true
	if req.IsPublished != nil {
		published = *req.IsPublished
	}
	req.IsPublished = &published

	return s.repo.CreateStatusPageComponentWithAudit(ctx, actor.ID, req)
}

// UpdateComponent updates curated metadata or publish state of a status page
// component (global admin only, atomically audited).
func (s *StatusPageService) UpdateComponent(ctx context.Context, actor AuthenticatedUser, id uint64, req model.StatusPageComponentPatchRequest) (model.StatusPageComponent, error) {
	if err := requireGlobalAdminStatusPageActor(ctx, actor); err != nil {
		return model.StatusPageComponent{}, err
	}
	if id == 0 {
		return model.StatusPageComponent{}, fmt.Errorf("%w: component id must be positive", ErrValidationFailed)
	}
	if req.DisplayName == nil && req.ComponentGroup == nil && req.Description == nil && req.DisplayOrder == nil && req.IsPublished == nil {
		return model.StatusPageComponent{}, fmt.Errorf("%w: at least one updatable field is required", ErrValidationFailed)
	}
	if req.DisplayName != nil {
		v, err := model.ValidateStatusPlainText("displayName", *req.DisplayName, 1, model.MaxStatusComponentDisplayNameRunes, false)
		if err != nil {
			return model.StatusPageComponent{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.DisplayName = &v
	}
	if req.ComponentGroup != nil {
		v, err := model.ValidateStatusPlainText("componentGroup", *req.ComponentGroup, 1, model.MaxStatusComponentGroupRunes, false)
		if err != nil {
			return model.StatusPageComponent{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.ComponentGroup = &v
	}
	if req.Description != nil {
		v, err := model.ValidateStatusPlainText("description", *req.Description, 0, model.MaxStatusComponentDescriptionRunes, true)
		if err != nil {
			return model.StatusPageComponent{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.Description = &v
	}
	if req.DisplayOrder != nil {
		if *req.DisplayOrder < model.MinStatusComponentDisplayOrder || *req.DisplayOrder > model.MaxStatusComponentDisplayOrder {
			return model.StatusPageComponent{}, fmt.Errorf("%w: displayOrder must be between %d and %d", ErrValidationFailed, model.MinStatusComponentDisplayOrder, model.MaxStatusComponentDisplayOrder)
		}
	}
	return s.repo.UpdateStatusPageComponentWithAudit(ctx, actor.ID, id, req)
}

// DeleteComponent removes a curated status page component (global admin only, atomically audited).
func (s *StatusPageService) DeleteComponent(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if err := requireGlobalAdminStatusPageActor(ctx, actor); err != nil {
		return err
	}
	if id == 0 {
		return fmt.Errorf("%w: component id must be positive", ErrValidationFailed)
	}
	return s.repo.DeleteStatusPageComponentWithAudit(ctx, actor.ID, id)
}

// ListIncidentUpdates returns curated stakeholder updates for one incident
// within the caller's live AccessScope (404 incident_not_found out-of-scope).
func (s *StatusPageService) ListIncidentUpdates(ctx context.Context, actor AuthenticatedUser, incidentID uint64) (model.IncidentStatusUpdateListResponse, error) {
	if actor.ID == 0 {
		return model.IncidentStatusUpdateListResponse{}, ErrQueryCredentialForbidden
	}
	if incidentID == 0 {
		return model.IncidentStatusUpdateListResponse{}, fmt.Errorf("%w: incident id must be positive", ErrValidationFailed)
	}
	items, err := s.repo.ListIncidentStatusUpdates(ctx, incidentID)
	if err != nil {
		return model.IncidentStatusUpdateListResponse{}, err
	}
	if items == nil {
		items = []model.IncidentStatusUpdate{}
	}
	return model.IncidentStatusUpdateListResponse{Items: items}, nil
}

// CreateIncidentUpdate creates a curated stakeholder update for an incident
// within the caller's live AccessScope (non-viewer operator only, atomically audited + timeline).
func (s *StatusPageService) CreateIncidentUpdate(ctx context.Context, actor AuthenticatedUser, incidentID uint64, req model.IncidentStatusUpdateCreateRequest) (model.IncidentStatusUpdate, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.IncidentStatusUpdate{}, ErrQueryCredentialForbidden
	}
	if incidentID == 0 {
		return model.IncidentStatusUpdate{}, fmt.Errorf("%w: incident id must be positive", ErrValidationFailed)
	}
	phase, err := model.ValidateStatusUpdatePhase(req.StatusPhase)
	if err != nil {
		return model.IncidentStatusUpdate{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	req.StatusPhase = phase

	impact, err := model.ValidateStatusUpdateImpact(req.ImpactLevel)
	if err != nil {
		return model.IncidentStatusUpdate{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	req.ImpactLevel = impact

	headline, err := model.ValidateStatusPlainText("headline", req.Headline, 1, model.MaxStatusUpdateHeadlineRunes, false)
	if err != nil {
		return model.IncidentStatusUpdate{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	req.Headline = headline

	message, err := model.ValidateStatusPlainText("message", req.Message, 1, model.MaxStatusUpdateMessageRunes, true)
	if err != nil {
		return model.IncidentStatusUpdate{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	req.Message = message

	published := true
	if req.IsPublished != nil {
		published = *req.IsPublished
	}
	req.IsPublished = &published

	return s.repo.CreateIncidentStatusUpdateWithAudit(ctx, actor, incidentID, req)
}

// UpdateIncidentUpdate edits or retracts (isPublished: false) an existing
// stakeholder update on an in-scope incident (non-viewer operator only).
func (s *StatusPageService) UpdateIncidentUpdate(ctx context.Context, actor AuthenticatedUser, incidentID, updateID uint64, req model.IncidentStatusUpdatePatchRequest) (model.IncidentStatusUpdate, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.IncidentStatusUpdate{}, ErrQueryCredentialForbidden
	}
	if incidentID == 0 {
		return model.IncidentStatusUpdate{}, fmt.Errorf("%w: incident id must be positive", ErrValidationFailed)
	}
	if updateID == 0 {
		return model.IncidentStatusUpdate{}, fmt.Errorf("%w: status update id must be positive", ErrValidationFailed)
	}
	if req.StatusPhase == nil && req.ImpactLevel == nil && req.Headline == nil && req.Message == nil && req.IsPublished == nil {
		return model.IncidentStatusUpdate{}, fmt.Errorf("%w: at least one updatable field is required", ErrValidationFailed)
	}
	if req.StatusPhase != nil {
		v, err := model.ValidateStatusUpdatePhase(*req.StatusPhase)
		if err != nil {
			return model.IncidentStatusUpdate{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.StatusPhase = &v
	}
	if req.ImpactLevel != nil {
		v, err := model.ValidateStatusUpdateImpact(*req.ImpactLevel)
		if err != nil {
			return model.IncidentStatusUpdate{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.ImpactLevel = &v
	}
	if req.Headline != nil {
		v, err := model.ValidateStatusPlainText("headline", *req.Headline, 1, model.MaxStatusUpdateHeadlineRunes, false)
		if err != nil {
			return model.IncidentStatusUpdate{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.Headline = &v
	}
	if req.Message != nil {
		v, err := model.ValidateStatusPlainText("message", *req.Message, 1, model.MaxStatusUpdateMessageRunes, true)
		if err != nil {
			return model.IncidentStatusUpdate{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.Message = &v
	}
	return s.repo.UpdateIncidentStatusUpdateWithAudit(ctx, actor, incidentID, updateID, req)
}

// GetOverview returns the strictly redacted authenticated company-wide status
// overview accessible to ALL active authenticated users (admin, editor, viewer,
// global, and scoped) without exposing any internal/unpublished details (ADR-8).
func (s *StatusPageService) GetOverview(ctx context.Context, actor AuthenticatedUser) (model.StatusOverviewResponse, error) {
	if actor.ID == 0 {
		return model.StatusOverviewResponse{}, ErrQueryCredentialForbidden
	}
	resp, err := s.repo.GetStatusOverview(ctx)
	if err != nil {
		return model.StatusOverviewResponse{}, err
	}
	if resp.OverallStatus == "" {
		resp.OverallStatus = model.StatusPageStatusOperational
	}
	if resp.Groups == nil {
		resp.Groups = []model.StatusOverviewComponentGroup{}
	}
	if resp.ActiveIncidents == nil {
		resp.ActiveIncidents = []model.StatusOverviewIncident{}
	}
	if resp.RecentIncidents == nil {
		resp.RecentIncidents = []model.StatusOverviewIncident{}
	}
	if resp.MaintenanceWindows == nil {
		resp.MaintenanceWindows = []model.StatusOverviewMaintenanceWindow{}
	}
	return resp, nil
}
