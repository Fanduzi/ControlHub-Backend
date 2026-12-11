package service

import (
	"context"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// PostmortemDraftRepository is the consumer-owned persistence contract for
// private per-owner incident postmortem drafts and human-only promotion (ADR-3).
type PostmortemDraftRepository interface {
	GetPostmortemDraft(ctx context.Context, ownerUserID, incidentID uint64) (model.PostmortemDraft, error)
	UpsertPostmortemDraftWithAudit(
		ctx context.Context,
		ownerUserID uint64,
		machinePrincipalID *uint64,
		incidentID uint64,
		summary, rootCause, actionItems string,
		evidenceJSON *string,
		now time.Time,
	) (model.PostmortemDraft, error)
	DeletePostmortemDraftWithAudit(
		ctx context.Context,
		ownerUserID uint64,
		machinePrincipalID *uint64,
		incidentID uint64,
		now time.Time,
	) error
	PromotePostmortemDraftWithAudit(
		ctx context.Context,
		actorUserID uint64,
		incidentID uint64,
		now time.Time,
	) (model.PostmortemDraftPromoteResponse, error)
}

// PostmortemDraftService enforces strict owner isolation, content validation,
// personal-token MFA/audit boundaries, and human-only promotion to shared
// incidents.postmortem_* (ADR-3 / [W1-P0-5]).
type PostmortemDraftService struct {
	repo  PostmortemDraftRepository
	clock Clock
}

// NewPostmortemDraftService constructs a PostmortemDraftService.
func NewPostmortemDraftService(repo PostmortemDraftRepository, clock Clock) *PostmortemDraftService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &PostmortemDraftService{repo: repo, clock: clock}
}

// Get returns the caller's private postmortem draft for an in-scope incident.
func (s *PostmortemDraftService) Get(ctx context.Context, ownerUserID, incidentID uint64) (model.PostmortemDraft, error) {
	if ownerUserID == 0 {
		return model.PostmortemDraft{}, ErrQueryCredentialForbidden
	}
	if incidentID == 0 {
		return model.PostmortemDraft{}, fmt.Errorf("%w: incident id must be positive", ErrValidationFailed)
	}
	return s.repo.GetPostmortemDraft(ctx, ownerUserID, incidentID)
}

// Upsert saves or updates the caller's private postmortem draft for an in-scope incident.
func (s *PostmortemDraftService) Upsert(
	ctx context.Context,
	ownerUserID uint64,
	machinePrincipalID *uint64,
	incidentID uint64,
	req model.PostmortemDraftUpsertRequest,
) (model.PostmortemDraft, error) {
	if ownerUserID == 0 {
		return model.PostmortemDraft{}, ErrQueryCredentialForbidden
	}
	if incidentID == 0 {
		return model.PostmortemDraft{}, fmt.Errorf("%w: incident id must be positive", ErrValidationFailed)
	}
	summary, rootCause, actionItems, evidenceJSON, err := model.ValidatePostmortemDraftContent(req)
	if err != nil {
		return model.PostmortemDraft{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	return s.repo.UpsertPostmortemDraftWithAudit(ctx, ownerUserID, machinePrincipalID, incidentID, summary, rootCause, actionItems, evidenceJSON, now)
}

// Delete discards the caller's private postmortem draft for an in-scope incident.
func (s *PostmortemDraftService) Delete(ctx context.Context, ownerUserID uint64, machinePrincipalID *uint64, incidentID uint64) error {
	if ownerUserID == 0 {
		return ErrQueryCredentialForbidden
	}
	if incidentID == 0 {
		return fmt.Errorf("%w: incident id must be positive", ErrValidationFailed)
	}
	return s.repo.DeletePostmortemDraftWithAudit(ctx, ownerUserID, machinePrincipalID, incidentID, s.clock.Now().UTC().Truncate(time.Microsecond))
}

// Promote atomically copies the human operator's private draft into the shared
// incident postmortem. Personal and service machine tokens are strictly forbidden.
func (s *PostmortemDraftService) Promote(ctx context.Context, actor AuthenticatedUser, incidentID uint64) (model.PostmortemDraftPromoteResponse, error) {
	if IsPersonalMachineContext(ctx) {
		return model.PostmortemDraftPromoteResponse{}, ErrMachineScopeDenied
	}
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.PostmortemDraftPromoteResponse{}, ErrQueryCredentialForbidden
	}
	if incidentID == 0 {
		return model.PostmortemDraftPromoteResponse{}, fmt.Errorf("%w: incident id must be positive", ErrValidationFailed)
	}
	return s.repo.PromotePostmortemDraftWithAudit(ctx, actor.ID, incidentID, s.clock.Now().UTC().Truncate(time.Microsecond))
}
