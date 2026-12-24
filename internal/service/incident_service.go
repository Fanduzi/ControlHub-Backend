package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const (
	incidentDetailAlertLimit    = 100
	incidentDetailTimelineLimit = 200
	incidentDeploymentLimit     = 20
	incidentDeploymentWindow    = 24 * time.Hour
)

// IncidentRepository is the consumer-owned persistence interface for incidents,
// timeline events, postmortem updates, generic incident_links, and atomic outbox writes.
type IncidentRepository interface {
	ListIncidents(ctx context.Context, q model.IncidentListQuery) ([]model.Incident, int, error)
	GetIncidentByID(ctx context.Context, id uint64) (*model.Incident, error)
	ListIncidentAlerts(ctx context.Context, incidentID uint64, limit int) ([]model.IncidentAlert, error)
	ListIncidentTimeline(ctx context.Context, incidentID uint64, limit int) ([]model.IncidentTimelineEvent, error)
	ListIncidentLinks(ctx context.Context, incidentID uint64) ([]model.IncidentLink, error)
	GetIncidentResourceSummary(ctx context.Context, resourceID uint64) (*model.IncidentResourceSummary, error)
	GetIncidentTeamSummary(ctx context.Context, teamID uint64) (*model.TeamSummary, error)
	GetVisibleSharedInvestigation(ctx context.Context, callerUserID, runID uint64) (*model.IncidentInvestigationSummary, bool, error)
	CreateManualIncidentWithAudit(ctx context.Context, actorUserID uint64, req model.CreateIncidentRequest, now time.Time) (model.Incident, error)
	TransitionIncidentWithAudit(ctx context.Context, actorUserID, incidentID uint64, targetStatus, note string, now time.Time) (model.Incident, error)
	AddIncidentNoteWithAudit(ctx context.Context, actorUserID, incidentID uint64, message string, now time.Time) (model.IncidentTimelineEvent, error)
	UpdateIncidentPostmortemWithAudit(ctx context.Context, actorUserID, incidentID uint64, req model.IncidentPostmortemRequest, now time.Time) (model.Incident, error)
	LinkIncidentInvestigationWithAudit(ctx context.Context, actorUserID, incidentID, runID uint64, now time.Time) (model.Incident, error)
}

// IncidentRunbookSuggester resolves published, live-AccessScope-visible SOPs
// matching an incident's ruleKey and/or non-restricted resourceType ([W1-P0-10]).
type IncidentRunbookSuggester interface {
	ListSuggestedRunbooksForIncident(ctx context.Context, ruleKey *string, resourceType string, limit int) ([]model.SuggestedRunbookSummary, error)
}

// IncidentService implements scoped incident command, lifecycle transitions,
// live read-time AccessScope re-filtering of correlated context (1-hop topology,
// 24h deployments across all tiers, linked shared investigations, suggested SOPs),
// notes, and postmortem.
type IncidentService struct {
	repo             IncidentRepository
	topology         *TopologyService
	deployments      DeploymentRepository
	runbookSuggester IncidentRunbookSuggester
	clock            Clock
	onIncident       func(severity, action string)
}

// WithMetricsObserver attaches a low-cardinality metric hook for incident lifecycle events.
func (s *IncidentService) WithMetricsObserver(fn func(severity, action string)) *IncidentService {
	if s != nil {
		s.onIncident = fn
	}
	return s
}

// WithRunbookSuggester attaches scoped Suggested Runbook resolution to GET /incidents/{id}.
func (s *IncidentService) WithRunbookSuggester(suggester IncidentRunbookSuggester) *IncidentService {
	if s != nil && suggester != nil {
		s.runbookSuggester = suggester
	}
	return s
}

// NewIncidentService constructs an IncidentService backed by repo, optional
// topology service, and optional deployment repository.
func NewIncidentService(repo IncidentRepository, topology *TopologyService, deployments DeploymentRepository, clock Clock) *IncidentService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &IncidentService{
		repo:        repo,
		topology:    topology,
		deployments: deployments,
		clock:       clock,
	}
}

// List returns paginated incidents visible under the caller's live AccessScope
// evaluated against immutable denormalized scope columns OR owning_team_id.
func (s *IncidentService) List(ctx context.Context, q model.IncidentListQuery) (model.IncidentListResponse, error) {
	if q.PageSize > model.MaxIncidentListPageSize {
		q.PageSize = model.MaxIncidentListPageSize
	}
	page, pageSize := model.NormalizePagination(q.Page, q.PageSize)
	q.Page = page
	q.PageSize = pageSize

	if len(q.Statuses) > 0 {
		validated := make([]string, 0, len(q.Statuses))
		for _, raw := range q.Statuses {
			st, err := model.ValidateIncidentStatus(raw)
			if err != nil {
				return model.IncidentListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
			}
			validated = append(validated, st)
		}
		q.Statuses = model.DedupStrings(validated)
	}
	if len(q.Severities) > 0 {
		validated := make([]string, 0, len(q.Severities))
		for _, raw := range q.Severities {
			sev, err := model.ValidateIncidentSeverity(raw)
			if err != nil {
				return model.IncidentListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
			}
			validated = append(validated, sev)
		}
		q.Severities = model.DedupStrings(validated)
	}
	if q.Query != "" {
		cleanQ, err := model.ValidateIncidentText("q", q.Query, 0, model.MaxIncidentSearchQueryLen, false)
		if err != nil {
			return model.IncidentListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		q.Query = cleanQ
	}

	items, total, err := s.repo.ListIncidents(ctx, q)
	if err != nil {
		return model.IncidentListResponse{}, err
	}
	if items == nil {
		items = []model.Incident{}
	}
	return model.IncidentListResponse{
		Items:    items,
		PageInfo: model.NewPageInfo(page, pageSize, total),
	}, nil
}

// GetDetail returns the full incident view after re-verifying live AccessScope
// on every correlated reference (CI, 1-hop topology, 24h deployments, linked
// shared investigations). Out-of-scope CIs and investigations render strictly
// as {id, restricted: true} stubs ([W1-P0-11], [W1-P0-12]).
func (s *IncidentService) GetDetail(ctx context.Context, viewerUserID uint64, id uint64) (model.IncidentDetail, error) {
	if id == 0 {
		return model.IncidentDetail{}, fmt.Errorf("%w: incident id must be positive", ErrValidationFailed)
	}
	inc, err := s.repo.GetIncidentByID(ctx, id)
	if err != nil {
		return model.IncidentDetail{}, err
	}
	if err := RequirePersonalMFAForProductionTier(ctx, inc.EnvironmentTier); err != nil {
		return model.IncidentDetail{}, err
	}
	alerts, err := s.repo.ListIncidentAlerts(ctx, inc.ID, incidentDetailAlertLimit)
	if err != nil {
		return model.IncidentDetail{}, err
	}
	if alerts == nil {
		alerts = []model.IncidentAlert{}
	}
	timeline, err := s.repo.ListIncidentTimeline(ctx, inc.ID, incidentDetailTimelineLimit)
	if err != nil {
		return model.IncidentDetail{}, err
	}
	if timeline == nil {
		timeline = []model.IncidentTimelineEvent{}
	}
	links, err := s.repo.ListIncidentLinks(ctx, inc.ID)
	if err != nil {
		return model.IncidentDetail{}, err
	}
	if links == nil {
		links = []model.IncidentLink{}
	}

	detail := model.IncidentDetail{
		Incident:           *inc,
		Alerts:             alerts,
		Timeline:           timeline,
		DeploymentReceipts: []model.DeploymentReceipt{},
		LinkedResources:    []model.IncidentInvestigationSummary{},
		Links:              links,
		SuggestedRunbooks:  []model.SuggestedRunbookSummary{},
	}

	if inc.OwningTeamID != nil && *inc.OwningTeamID > 0 {
		team, teamErr := s.repo.GetIncidentTeamSummary(ctx, *inc.OwningTeamID)
		if teamErr == nil && team != nil {
			detail.OwningTeam = team
		}
	}

	// Re-resolve correlated CI under viewer's live AccessScope.
	// If out-of-scope, return {id, restricted: true} stub with zero topology/deployments!
	if inc.ResourceID != nil && *inc.ResourceID > 0 {
		resSummary, resErr := s.repo.GetIncidentResourceSummary(ctx, *inc.ResourceID)
		if resErr == nil {
			if resSummary == nil {
				detail.Resource = &model.IncidentResourceSummary{
					ID:         *inc.ResourceID,
					Restricted: true,
				}
				sanitizeRestrictedForensicsTimeline(detail.Timeline)
			} else {
				// Re-check live CI tier in case the CI was reassigned to production
				// after this incident's immutable scope snapshot was captured ([P1-1]).
				if err := RequirePersonalMFAForProductionTier(ctx, &resSummary.EnvironmentTier); err != nil {
					return model.IncidentDetail{}, err
				}
				detail.Resource = resSummary

				var inScopeServiceIDs []uint64
				seenSvc := make(map[uint64]struct{})
				if resSummary.ResourceType == string(model.ResourceTypeService) {
					inScopeServiceIDs = append(inScopeServiceIDs, resSummary.ID)
					seenSvc[resSummary.ID] = struct{}{}
				}

				if s.topology != nil {
					if graph, topoErr := s.topology.BuildTopologyContext(ctx, model.TopologyQuery{
						RootID:        resSummary.ID,
						EnvironmentID: resSummary.EnvironmentID,
						Depth:         1,
					}); topoErr == nil && graph != nil {
						nodes := graph.Nodes
						if nodes == nil {
							nodes = []model.TopologyNode{}
						}
						edges := graph.Edges
						if edges == nil {
							edges = []model.TopologyEdge{}
						}
						detail.TopologySummary = &model.IncidentTopologySummary{
							RootResourceID: resSummary.ID,
							Nodes:          nodes,
							Edges:          edges,
							Truncated:      graph.Truncated,
						}
						for _, node := range nodes {
							if node.Restricted || node.Archived || node.ResourceType != model.ResourceTypeService {
								continue
							}
							if _, dup := seenSvc[node.ID]; !dup {
								seenSvc[node.ID] = struct{}{}
								inScopeServiceIDs = append(inScopeServiceIDs, node.ID)
							}
						}
					}
				}

				// ADR-1: correlate recent 24h deployments across ALL tiers (including production)
				// strictly for non-restricted in-scope service IDs.
				if s.deployments != nil && len(inScopeServiceIDs) > 0 {
					now := s.clock.Now().UTC().Truncate(time.Microsecond)
					through := now
					if inc.TriggeredAt.After(through) {
						through = inc.TriggeredAt
					}
					from := inc.TriggeredAt.Add(-incidentDeploymentWindow)
					if receipts, depErr := s.deployments.ListDeployments(ctx, resSummary.EnvironmentID, inScopeServiceIDs, from, through, incidentDeploymentLimit); depErr == nil && len(receipts) > 0 {
						detail.DeploymentReceipts = receipts
					}
				}
			}
		}
	}

	// Re-resolve every linked investigation under viewer's live AccessScope ([W1-P0-12]).
	for _, lk := range links {
		if lk.LinkType != model.IncidentLinkTypeInvestigation {
			continue
		}
		inv, _, invErr := s.repo.GetVisibleSharedInvestigation(ctx, viewerUserID, lk.TargetID)
		if invErr != nil {
			continue
		}
		if inv == nil {
			stub := model.IncidentInvestigationSummary{ID: lk.TargetID, Restricted: true}
			detail.LinkedResources = append(detail.LinkedResources, stub)
			if detail.LinkedInvestigation == nil {
				cp := stub
				detail.LinkedInvestigation = &cp
			}
		} else {
			detail.LinkedResources = append(detail.LinkedResources, *inv)
			if detail.LinkedInvestigation == nil {
				cp := *inv
				detail.LinkedInvestigation = &cp
			}
		}
	}

	if s.runbookSuggester != nil {
		resType := ""
		if detail.Resource != nil && !detail.Resource.Restricted {
			resType = detail.Resource.ResourceType
		}
		if suggested, sugErr := s.runbookSuggester.ListSuggestedRunbooksForIncident(ctx, inc.RuleKey, resType, 10); sugErr == nil && len(suggested) > 0 {
			detail.SuggestedRunbooks = suggested
		}
	}

	return detail, nil
}

// sanitizeRestrictedForensicsTimeline scrubs any forensics_captured timeline
// event when the incident's correlated resource is outside the reader's live
// AccessScope so database telemetry never leaks through GET /incidents/{id}.
func sanitizeRestrictedForensicsTimeline(events []model.IncidentTimelineEvent) {
	for i := range events {
		if events[i].EventType != model.IncidentTimelineForensicsCaptured {
			continue
		}
		events[i].Message = "Database forensics snapshot captured"
		if len(events[i].Metadata) > 0 {
			safe := make(map[string]any, 2)
			if v, ok := events[i].Metadata["forensicsSnapshotId"]; ok {
				safe["forensicsSnapshotId"] = v
			}
			if v, ok := events[i].Metadata["captureStatus"]; ok {
				safe["captureStatus"] = v
			}
			events[i].Metadata = safe
		}
	}
}

// CreateManual creates an operator-initiated incident and enqueues incident.triggered
// in ops_event_outbox within the same MySQL transaction.
func (s *IncidentService) CreateManual(ctx context.Context, actor AuthenticatedUser, req model.CreateIncidentRequest) (model.Incident, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.Incident{}, ErrQueryCredentialForbidden
	}
	title, err := model.ValidateIncidentText("title", req.Title, 1, model.MaxIncidentTitleRunes, false)
	if err != nil {
		return model.Incident{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	summary, err := model.ValidateIncidentText("summary", req.Summary, 0, model.MaxIncidentSummaryRunes, true)
	if err != nil {
		return model.Incident{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	severity, err := model.ValidateIncidentSeverity(req.Severity)
	if err != nil {
		return model.Incident{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if err := validateOptionalPositiveID("resourceId", req.ResourceID); err != nil {
		return model.Incident{}, err
	}
	if err := validateOptionalPositiveID("environmentId", req.EnvironmentID); err != nil {
		return model.Incident{}, err
	}
	if err := validateOptionalPositiveID("owningTeamId", req.OwningTeamID); err != nil {
		return model.Incident{}, err
	}
	if err := validateOptionalPositiveID("assigneeUserId", req.AssigneeUserID); err != nil {
		return model.Incident{}, err
	}

	if scope, ok := model.AccessScopeFromContext(ctx); ok && scope.IsRestricted() {
		if req.ResourceID == nil && req.OwningTeamID == nil {
			return model.Incident{}, ErrQueryCredentialForbidden
		}
		if req.OwningTeamID != nil && !scope.HasTeam(*req.OwningTeamID) {
			return model.Incident{}, ErrIncidentNotFound
		}
	}

	req.Title = title
	req.Summary = summary
	req.Severity = severity
	created, err := s.repo.CreateManualIncidentWithAudit(ctx, actor.ID, req, s.clock.Now().UTC().Truncate(time.Microsecond))
	if err == nil && s.onIncident != nil {
		s.onIncident(created.Severity, "created")
	}
	return created, err
}

// Transition performs an atomic, audited lifecycle transition (acknowledged,
// mitigated, resolved, or reopened -> triggered) with timeline and outbox enqueue.
func (s *IncidentService) Transition(ctx context.Context, actor AuthenticatedUser, id uint64, targetStatus string, req model.IncidentTransitionRequest) (model.Incident, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.Incident{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.Incident{}, fmt.Errorf("%w: incident id must be positive", ErrValidationFailed)
	}
	note, err := model.ValidateIncidentText("note", req.Note, 0, model.MaxIncidentNoteRunes, true)
	if err != nil {
		return model.Incident{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	updated, err := s.repo.TransitionIncidentWithAudit(ctx, actor.ID, id, targetStatus, note, s.clock.Now().UTC().Truncate(time.Microsecond))
	if err == nil && s.onIncident != nil {
		action := strings.ToLower(strings.TrimSpace(targetStatus))
		if action == model.IncidentStatusTriggered {
			action = "reopened"
		}
		s.onIncident(updated.Severity, action)
	}
	return updated, err
}

// AddNote appends a human operator note to an in-scope incident timeline.
func (s *IncidentService) AddNote(ctx context.Context, actor AuthenticatedUser, id uint64, req model.IncidentNoteRequest) (model.IncidentTimelineEvent, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.IncidentTimelineEvent{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.IncidentTimelineEvent{}, fmt.Errorf("%w: incident id must be positive", ErrValidationFailed)
	}
	msg, err := model.ValidateIncidentText("message", req.Message, 1, model.MaxIncidentNoteRunes, true)
	if err != nil {
		return model.IncidentTimelineEvent{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	return s.repo.AddIncidentNoteWithAudit(ctx, actor.ID, id, msg, s.clock.Now().UTC().Truncate(time.Microsecond))
}

// UpdatePostmortem updates postmortem summary, root cause, and/or action items.
func (s *IncidentService) UpdatePostmortem(ctx context.Context, actor AuthenticatedUser, id uint64, req model.IncidentPostmortemRequest) (model.Incident, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.Incident{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.Incident{}, fmt.Errorf("%w: incident id must be positive", ErrValidationFailed)
	}
	if req.Summary == nil && req.RootCause == nil && req.ActionItems == nil {
		return model.Incident{}, fmt.Errorf("%w: at least one postmortem field must be provided", ErrValidationFailed)
	}
	if req.Summary != nil {
		v, err := model.ValidateIncidentText("summary", *req.Summary, 0, model.MaxIncidentPostmortemSummaryLen, true)
		if err != nil {
			return model.Incident{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.Summary = &v
	}
	if req.RootCause != nil {
		v, err := model.ValidateIncidentText("rootCause", *req.RootCause, 0, model.MaxIncidentPostmortemFieldLen, true)
		if err != nil {
			return model.Incident{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.RootCause = &v
	}
	if req.ActionItems != nil {
		v, err := model.ValidateIncidentText("actionItems", *req.ActionItems, 0, model.MaxIncidentPostmortemFieldLen, true)
		if err != nil {
			return model.Incident{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.ActionItems = &v
	}
	return s.repo.UpdateIncidentPostmortemWithAudit(ctx, actor.ID, id, req, s.clock.Now().UTC().Truncate(time.Microsecond))
}

// LinkInvestigation links an in-scope SHARED service_investigation_runs row
// into incident_links(link_type='investigation') ([W1-P0-12]).
func (s *IncidentService) LinkInvestigation(ctx context.Context, actor AuthenticatedUser, id uint64, req model.IncidentLinkInvestigationRequest) (model.Incident, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.Incident{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.Incident{}, fmt.Errorf("%w: incident id must be positive", ErrValidationFailed)
	}
	if req.InvestigationRunID == 0 {
		return model.Incident{}, fmt.Errorf("%w: investigationRunId must be a positive integer", ErrValidationFailed)
	}
	return s.repo.LinkIncidentInvestigationWithAudit(ctx, actor.ID, id, req.InvestigationRunID, s.clock.Now().UTC().Truncate(time.Microsecond))
}

// ValidateIncidentTransition checks whether transitioning from current -> target
// is allowed by the operational incident state machine.
func ValidateIncidentTransition(current, target string) error {
	cur := strings.ToLower(strings.TrimSpace(current))
	tgt := strings.ToLower(strings.TrimSpace(target))
	switch tgt {
	case model.IncidentStatusAcknowledged:
		if cur == model.IncidentStatusTriggered {
			return nil
		}
	case model.IncidentStatusMitigated:
		if cur == model.IncidentStatusTriggered || cur == model.IncidentStatusAcknowledged {
			return nil
		}
	case model.IncidentStatusResolved:
		if cur == model.IncidentStatusTriggered || cur == model.IncidentStatusAcknowledged || cur == model.IncidentStatusMitigated {
			return nil
		}
	case model.IncidentStatusTriggered:
		if cur == model.IncidentStatusResolved {
			return nil
		}
	}
	return fmt.Errorf("%w: cannot transition incident from %s to %s", ErrIncidentInvalidTransition, cur, tgt)
}
