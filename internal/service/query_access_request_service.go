// Package service provides business logic for controlled query access and export approval workflows.
package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

var (
	// ErrQueryAccessRequestNotFound is returned when a query access request does
	// not exist or is hidden from the caller (404 isolation).
	ErrQueryAccessRequestNotFound = errors.New("query access request not found")

	// ErrQueryAccessRequestConflict is returned when a request cannot transition
	// from its current durable or time-bounded state (including concurrent updates).
	ErrQueryAccessRequestConflict = errors.New("query access request cannot transition from its current state")

	// ErrQueryAccessSelfApprovalForbidden is returned when an administrator
	// attempts to approve or reject a request they submitted themselves.
	ErrQueryAccessSelfApprovalForbidden = errors.New("requester cannot approve or reject their own access request")

	// ErrQueryAccessForbidden is returned when a non-admin attempts an
	// administrator-only review or revocation action.
	ErrQueryAccessForbidden = errors.New("admin role is required")
)

const (
	auditEventQueryAccessSubmitted = "query_access_request.submitted"
	auditEventQueryAccessApproved  = "query_access_request.approved"
	auditEventQueryAccessRejected  = "query_access_request.rejected"
	auditEventQueryAccessRevoked   = "query_access_request.revoked"
	auditEventQueryAccessCanceled  = "query_access_request.canceled"
)

// QueryAccessRequestStore defines durable persistence for query access requests.
type QueryAccessRequestStore interface {
	HasQueryTarget(ctx context.Context, targetResourceID uint64) (bool, error)
	Create(ctx context.Context, requesterUserID uint64, input model.QueryAccessRequestCreateInput, now time.Time) (model.QueryAccessRequest, error)
	GetByID(ctx context.Context, id uint64) (model.QueryAccessRequest, error)
	List(ctx context.Context, filter model.QueryAccessRequestListFilter, now time.Time) ([]model.QueryAccessRequest, error)
	Cancel(ctx context.Context, id, requesterUserID uint64, now time.Time) (model.QueryAccessRequest, error)
	Approve(ctx context.Context, id, reviewerUserID uint64, durationMinutes int, decisionNote string, approvedAt, expiresAt time.Time) (model.QueryAccessRequest, error)
	Reject(ctx context.Context, id, reviewerUserID uint64, decisionNote string, now time.Time) (model.QueryAccessRequest, error)
	Revoke(ctx context.Context, id, reviewerUserID uint64, decisionNote string, revokedAt time.Time) (model.QueryAccessRequest, error)
	ListActiveGrantsForTargets(ctx context.Context, requesterUserID uint64, targetResourceIDs []uint64, now time.Time) (map[uint64][]model.QueryAccessGrantSummary, error)
}

// QueryAccessAuditWriter records immutable audit events with structured changes.
type QueryAccessAuditWriter interface {
	InsertAuditEventWithChanges(ctx context.Context, actorUserID uint64, targetResourceID uint64, eventType string, result string, changes []model.AuditChange) error
}

// transactionalQueryAccessRequestStore commits each state transition and its
// structured audit event in a single database transaction.
type transactionalQueryAccessRequestStore interface {
	CreateWithAudit(ctx context.Context, requesterUserID uint64, input model.QueryAccessRequestCreateInput, now time.Time, eventType, result string, changes []model.AuditChange) (model.QueryAccessRequest, error)
	CancelWithAudit(ctx context.Context, id, requesterUserID, targetResourceID uint64, now time.Time, eventType, result string, changes []model.AuditChange) (model.QueryAccessRequest, error)
	ApproveWithAudit(ctx context.Context, id, reviewerUserID, targetResourceID uint64, durationMinutes int, decisionNote string, approvedAt, expiresAt time.Time, eventType, result string, changes []model.AuditChange) (model.QueryAccessRequest, error)
	RejectWithAudit(ctx context.Context, id, reviewerUserID, targetResourceID uint64, decisionNote string, now time.Time, eventType, result string, changes []model.AuditChange) (model.QueryAccessRequest, error)
	RevokeWithAudit(ctx context.Context, id, reviewerUserID, targetResourceID uint64, decisionNote string, revokedAt time.Time, eventType, result string, changes []model.AuditChange) (model.QueryAccessRequest, error)
}

// QueryAccessRequestService orchestrates submission, listing, cancellation,
// admin approval/rejection/revocation, active-grant projection, and auditing
// for controlled query access and export exception requests.
type QueryAccessRequestService struct {
	store              QueryAccessRequestStore
	audit              QueryAccessAuditWriter
	clock              Clock
	webhooks           GovernanceWebhookEmitter
	disclosurePolicies QueryDisclosureReader
}

// NewQueryAccessRequestService constructs a QueryAccessRequestService.
func NewQueryAccessRequestService(store QueryAccessRequestStore, audit QueryAccessAuditWriter, clock Clock) *QueryAccessRequestService {
	return &QueryAccessRequestService{
		store: store,
		audit: audit,
		clock: clock,
	}
}

// WithDisclosurePolicyReader attaches a live disclosure policy reader used to
// verify that disclosure_reveal requests strictly target existing masked_no_copy columns.
func (s *QueryAccessRequestService) WithDisclosurePolicyReader(reader QueryDisclosureReader) *QueryAccessRequestService {
	s.disclosurePolicies = reader
	return s
}

// WithWebhookEmitter attaches a non-blocking governance webhook dispatcher.
func (s *QueryAccessRequestService) WithWebhookEmitter(emitter GovernanceWebhookEmitter) *QueryAccessRequestService {
	s.webhooks = emitter
	return s
}

func (s *QueryAccessRequestService) emitWebhook(eventType string, actorID uint64, req model.QueryAccessRequest, envTier *string) {
	if s == nil || s.webhooks == nil {
		return
	}
	targetID := req.TargetResourceID
	summary := map[string]any{
		"entityType":               model.IMCallbackEntityQueryAccessRequest,
		"entityId":                 req.ID,
		"entityKey":                fmt.Sprintf("QAR-%06d", req.ID),
		"requestId":                req.ID,
		"kind":                     string(req.Kind),
		"status":                   string(req.Status),
		"requesterUserId":          req.RequesterUserID,
		"requestedDurationMinutes": req.RequestedDurationMinutes,
		"consolePath":              fmt.Sprintf("/query-access?requestId=%d", req.ID),
	}
	if req.TargetDisplayName != "" {
		summary["targetName"] = req.TargetDisplayName
	}
	if req.DatabaseName != "" {
		summary["databaseName"] = req.DatabaseName
	}
	if req.Kind == model.QueryAccessRequestKindDisclosureReveal {
		if req.SchemaName != "" {
			summary["schemaName"] = req.SchemaName
		}
		if req.ObjectName != "" {
			summary["objectName"] = req.ObjectName
		}
		if req.ColumnName != "" {
			summary["columnName"] = req.ColumnName
		}
		colParts := make([]string, 0, 3)
		if req.SchemaName != "" {
			colParts = append(colParts, req.SchemaName)
		} else if req.DatabaseName != "" {
			colParts = append(colParts, req.DatabaseName)
		}
		if req.ObjectName != "" {
			colParts = append(colParts, req.ObjectName)
		}
		if req.ColumnName != "" {
			colParts = append(colParts, req.ColumnName)
		}
		if len(colParts) > 0 {
			summary["columnPath"] = strings.Join(colParts, ".")
		}
	}
	if req.Reason != "" {
		summary["reason"] = req.Reason
	}
	if eventType == model.WebhookEventQueryAccessSubmitted {
		if envTier != nil && strings.TrimSpace(*envTier) != "" {
			summary["environmentTier"] = strings.ToLower(strings.TrimSpace(*envTier))
		}
		summary["imApprovalEligible"] = model.IsNonProductionEnvironmentTier(envTier) && req.ActorMachinePrincipalID == nil
		if req.ApprovalWorkflow != nil && req.ApprovalWorkflow.CurrentStageOrder != nil {
			summary["entityVersion"] = model.ComputeQueryAccessRevision(req.ApprovalWorkflow.WorkflowRound, *req.ApprovalWorkflow.CurrentStageOrder)
			summary["stepOrder"] = *req.ApprovalWorkflow.CurrentStageOrder
			summary["totalStages"] = req.ApprovalWorkflow.TotalStages
			for _, st := range req.ApprovalWorkflow.Steps {
				if st.StageOrder == *req.ApprovalWorkflow.CurrentStageOrder {
					summary["stageLabel"] = st.StageLabel
					break
				}
			}
		} else {
			summary["entityVersion"] = uint64(1)
		}
	}
	s.webhooks.Emit(model.GovernanceWebhookEvent{
		EventType:        eventType,
		OccurredAt:       s.now(),
		ActorUserID:      &actorID,
		TargetResourceID: &targetID,
		Summary:          summary,
	})
}

func (s *QueryAccessRequestService) now() time.Time {
	if s != nil && s.clock != nil {
		return s.clock.Now().UTC().Truncate(time.Millisecond)
	}
	return time.Now().UTC().Truncate(time.Millisecond)
}

type queryTargetTierStore interface {
	GetQueryTargetTier(ctx context.Context, targetResourceID uint64) (bool, *string, error)
}

type queryTargetInfoStore interface {
	GetQueryTargetInfo(ctx context.Context, targetResourceID uint64) (bool, string, *string, error)
}

type pgDefaultSchemaStore interface {
	GetPGDefaultSchema(ctx context.Context, targetResourceID uint64, databaseName string) (string, error)
}

type disclosurePolicyModeLookupStore interface {
	LookupDisclosurePolicyMode(ctx context.Context, targetResourceID uint64, database, schema, object, column string) (model.ResultDisclosureMode, bool, error)
}

type pendingDisclosureRevealStore interface {
	HasPendingDisclosureReveal(ctx context.Context, requesterUserID, targetResourceID uint64, database, schema, object, column string) (bool, error)
}

// Submit validates and creates a new pending query access, export exception,
// or temporary column-scoped disclosure reveal request.
func (s *QueryAccessRequestService) Submit(ctx context.Context, caller AuthenticatedUser, input model.QueryAccessRequestCreateInput) (model.QueryAccessRequest, error) {
	if pc, isPersonal := PersonalMachineCallerFromContext(ctx); isPersonal {
		// Personal tokens are restricted to pending target_access requests owned by
		// PersonalOwnerID; export_exception and disclosure_reveal remain strictly human-session only.
		if input.Kind != model.QueryAccessRequestKindTargetAccess {
			return model.QueryAccessRequest{}, ErrMachineScopeDenied
		}
		caller = AuthenticatedUser{ID: pc.OwnerUserID, Role: "editor"}
	}
	if caller.ID == 0 {
		return model.QueryAccessRequest{}, fmt.Errorf("%w: invalid actor identity", ErrValidationFailed)
	}
	if !input.Kind.Valid() {
		return model.QueryAccessRequest{}, fmt.Errorf("%w: kind must be target_access, export_exception, or disclosure_reveal", ErrValidationFailed)
	}
	if input.TargetResourceID == 0 {
		return model.QueryAccessRequest{}, fmt.Errorf("%w: targetResourceId must be a positive integer", ErrValidationFailed)
	}
	reason, err := validateQueryAccessText(input.Reason, "reason", model.QueryAccessMaxReasonRunes, true)
	if err != nil {
		return model.QueryAccessRequest{}, err
	}

	var (
		databaseName    string
		schemaName      string
		objectName      string
		columnName      string
		resolvedEnvTier *string
	)
	if input.Kind == model.QueryAccessRequestKindDisclosureReveal {
		if !model.IsAllowedDisclosureRevealDuration(input.RequestedDurationMinutes) {
			return model.QueryAccessRequest{}, fmt.Errorf("%w: requestedDurationMinutes for disclosure_reveal must be 15, 30, 60, or 240", ErrValidationFailed)
		}
		databaseName, err = validateDisclosureRevealIdentifier(input.DatabaseName, "databaseName", true)
		if err != nil {
			return model.QueryAccessRequest{}, err
		}
		schemaName, err = validateDisclosureRevealIdentifier(input.SchemaName, "schemaName", false)
		if err != nil {
			return model.QueryAccessRequest{}, err
		}
		objectName, err = validateDisclosureRevealIdentifier(input.ObjectName, "objectName", true)
		if err != nil {
			return model.QueryAccessRequest{}, err
		}
		columnName, err = validateDisclosureRevealIdentifier(input.ColumnName, "columnName", true)
		if err != nil {
			return model.QueryAccessRequest{}, err
		}

		exists, targetEngine, tier, err := s.resolveQueryTargetInfo(ctx, input.TargetResourceID)
		if err != nil {
			return model.QueryAccessRequest{}, err
		}
		if !exists {
			return model.QueryAccessRequest{}, ErrQueryTargetNotFound
		}
		resolvedEnvTier = tier
		eng := strings.ToLower(strings.TrimSpace(targetEngine))
		switch eng {
		case "mysql", "percona", "mariadb", "tidb", "postgresql":
		default:
			return model.QueryAccessRequest{}, fmt.Errorf("%w: disclosure_reveal is only supported for MySQL, TiDB, and PostgreSQL targets", ErrValidationFailed)
		}
		if eng == "postgresql" {
			if schemaName == "" {
				if defStore, ok := s.store.(pgDefaultSchemaStore); ok {
					defSchema, err := defStore.GetPGDefaultSchema(ctx, input.TargetResourceID, databaseName)
					if err != nil {
						return model.QueryAccessRequest{}, err
					}
					schemaName = defSchema
				}
				if schemaName == "" {
					schemaName = "public"
				}
			}
		} else if schemaName != "" {
			return model.QueryAccessRequest{}, fmt.Errorf("%w: schemaName must be empty for non-postgresql disclosure_reveal requests", ErrValidationFailed)
		}

		mode, found, err := s.lookupDisclosurePolicyMode(ctx, input.TargetResourceID, databaseName, schemaName, objectName, columnName)
		if err != nil {
			return model.QueryAccessRequest{}, err
		}
		if !found {
			return model.QueryAccessRequest{}, fmt.Errorf("%w: disclosure_reveal requires an existing masked_no_copy disclosure policy for this column", ErrValidationFailed)
		}
		if mode != model.ResultDisclosureMaskedNoCopy {
			return model.QueryAccessRequest{}, fmt.Errorf("%w: disclosure_reveal is only allowed for masked_no_copy columns", ErrValidationFailed)
		}

		hasDup, err := s.hasPendingDisclosureReveal(ctx, caller.ID, input.TargetResourceID, databaseName, schemaName, objectName, columnName)
		if err != nil {
			return model.QueryAccessRequest{}, err
		}
		if hasDup {
			return model.QueryAccessRequest{}, ErrQueryAccessRequestConflict
		}
	} else {
		if input.SchemaName != "" || input.ObjectName != "" || input.ColumnName != "" {
			return model.QueryAccessRequest{}, fmt.Errorf("%w: schemaName, objectName, and columnName are only allowed for disclosure_reveal requests", ErrValidationFailed)
		}
		databaseName, err = validateQueryAccessText(input.DatabaseName, "databaseName", model.QueryAccessMaxDatabaseNameRunes, false)
		if err != nil {
			return model.QueryAccessRequest{}, err
		}
		if !model.IsAllowedQueryAccessDuration(input.RequestedDurationMinutes) {
			return model.QueryAccessRequest{}, fmt.Errorf("%w: requestedDurationMinutes must be 60, 240, or 1440", ErrValidationFailed)
		}

		if tierStore, ok := s.store.(queryTargetTierStore); ok {
			exists, envTier, err := tierStore.GetQueryTargetTier(ctx, input.TargetResourceID)
			if err != nil {
				return model.QueryAccessRequest{}, err
			}
			if !exists {
				return model.QueryAccessRequest{}, ErrQueryTargetNotFound
			}
			resolvedEnvTier = envTier
			if IsPersonalMachineContext(ctx) {
				if err := RequireMFAForProductionTier(ctx, envTier); err != nil {
					return model.QueryAccessRequest{}, err
				}
			}
		} else {
			exists, err := s.store.HasQueryTarget(ctx, input.TargetResourceID)
			if err != nil {
				return model.QueryAccessRequest{}, err
			}
			if !exists {
				return model.QueryAccessRequest{}, ErrQueryTargetNotFound
			}
		}
	}

	normalized := model.QueryAccessRequestCreateInput{
		Kind:                     input.Kind,
		TargetResourceID:         input.TargetResourceID,
		DatabaseName:             databaseName,
		SchemaName:               schemaName,
		ObjectName:               objectName,
		ColumnName:               columnName,
		Reason:                   reason,
		RequestedDurationMinutes: input.RequestedDurationMinutes,
	}
	now := s.now()
	baseChanges := []model.AuditChange{
		{Field: "kind", Operation: model.AuditChangeAdd, After: string(normalized.Kind)},
		{Field: "requestedDurationMinutes", Operation: model.AuditChangeAdd, After: normalized.RequestedDurationMinutes},
		{Field: "status", Operation: model.AuditChangeAdd, After: string(model.QueryAccessRequestStatusPending)},
	}
	baseChanges = appendQueryAccessScopeAuditChanges(baseChanges, normalized.DatabaseName, normalized.SchemaName, normalized.ObjectName, normalized.ColumnName)
	if txStore, ok := s.store.(transactionalQueryAccessRequestStore); ok && s.audit != nil {
		created, err := txStore.CreateWithAudit(ctx, caller.ID, normalized, now, auditEventQueryAccessSubmitted, "submitted", baseChanges)
		if err != nil {
			return model.QueryAccessRequest{}, err
		}
		created.EffectiveStatus = model.ComputeQueryAccessEffectiveStatus(created.Status, created.ExpiresAt, now)
		if created.Status == model.QueryAccessRequestStatusApproved {
			s.emitWebhook(model.WebhookEventQueryAccessApproved, caller.ID, created, resolvedEnvTier)
		} else {
			s.emitWebhook(model.WebhookEventQueryAccessSubmitted, caller.ID, created, resolvedEnvTier)
		}
		return created, nil
	}

	created, err := s.store.Create(ctx, caller.ID, normalized, now)
	if err != nil {
		return model.QueryAccessRequest{}, err
	}
	created.EffectiveStatus = model.ComputeQueryAccessEffectiveStatus(created.Status, created.ExpiresAt, now)

	changes := append([]model.AuditChange{{Field: "requestId", Operation: model.AuditChangeAdd, After: created.ID}}, baseChanges...)
	if err := s.recordAudit(ctx, caller.ID, created.TargetResourceID, auditEventQueryAccessSubmitted, "submitted", changes); err != nil {
		return model.QueryAccessRequest{}, err
	}
	if created.Status == model.QueryAccessRequestStatusApproved {
		s.emitWebhook(model.WebhookEventQueryAccessApproved, caller.ID, created, resolvedEnvTier)
	} else {
		s.emitWebhook(model.WebhookEventQueryAccessSubmitted, caller.ID, created, resolvedEnvTier)
	}
	return created, nil
}

// List returns query access requests visible to caller, applying RBAC scoping
// and computing effectiveStatus against the current time.
func (s *QueryAccessRequestService) List(ctx context.Context, caller AuthenticatedUser, filter model.QueryAccessRequestListFilter) ([]model.QueryAccessRequest, error) {
	isPersonal := false
	if pc, ok := PersonalMachineCallerFromContext(ctx); ok {
		isPersonal = true
		caller = AuthenticatedUser{ID: pc.OwnerUserID, Role: "editor"}
	}
	if caller.ID == 0 {
		return nil, fmt.Errorf("%w: invalid actor identity", ErrValidationFailed)
	}
	scope := strings.TrimSpace(filter.Scope)
	if scope != "" && scope != "mine" && scope != "all" && scope != "approvable" {
		return nil, fmt.Errorf("%w: scope must be mine, all, or approvable", ErrValidationFailed)
	}
	if isPersonal {
		// Personal tokens are strictly bounded to their own requests regardless of scope=all/approvable.
		scope = "mine"
	}
	status := strings.TrimSpace(filter.Status)
	if status != "" && !isValidQueryAccessStatusFilter(status) {
		return nil, fmt.Errorf("%w: invalid status filter", ErrValidationFailed)
	}
	if filter.Kind != "" && !filter.Kind.Valid() {
		return nil, fmt.Errorf("%w: invalid kind filter", ErrValidationFailed)
	}
	if filter.TargetResourceID != nil && *filter.TargetResourceID == 0 {
		return nil, fmt.Errorf("%w: targetResourceId must be a positive integer", ErrValidationFailed)
	}
	if isPersonal {
		if filter.Kind != "" && filter.Kind != model.QueryAccessRequestKindTargetAccess {
			return nil, ErrMachineScopeDenied
		}
		// Personal tokens are strictly restricted to target_access before SQL
		// LIMIT/pagination so disclosure_reveal or export_exception rows never
		// leak or crowd out visible target_access rows.
		filter.Kind = model.QueryAccessRequestKindTargetAccess
		if state, ok := ActorMFAStateFromContext(ctx); ok && state.RequireForProductionAccess && !state.Enrolled {
			// ADR-2 fail-closed aggregate rule for unenrolled personal owners:
			// require an explicit verified non-production targetResourceId filter.
			if filter.TargetResourceID == nil || *filter.TargetResourceID == 0 {
				return nil, ErrMFAEnrollmentRequired
			}
			tierStore, ok := s.store.(queryTargetTierStore)
			if !ok {
				return nil, ErrMFAEnrollmentRequired
			}
			exists, envTier, err := tierStore.GetQueryTargetTier(ctx, *filter.TargetResourceID)
			if err != nil {
				return nil, err
			}
			if !exists {
				return nil, ErrMFAEnrollmentRequired
			}
			if err := RequireMFAForProductionTier(ctx, envTier); err != nil {
				return nil, err
			}
		}
	}

	if scope == "approvable" {
		if caller.Role == "viewer" {
			return []model.QueryAccessRequest{}, nil
		}
		status = string(model.QueryAccessRequestStatusPending)
	}
	resolved := model.QueryAccessRequestListFilter{
		Scope:            scope,
		Status:           status,
		Kind:             filter.Kind,
		TargetResourceID: filter.TargetResourceID,
	}
	// Non-admin callers are restricted to their own requests unless explicitly
	// querying scope=approvable (which filters strictly to pending items where
	// the caller is eligible to decide the current workflow stage).
	if scope != "approvable" && (caller.Role != "admin" || scope == "mine") {
		uid := caller.ID
		resolved.RequesterUserID = &uid
	}

	ctx = WithAuthenticatedActor(ctx, caller)
	now := s.now()
	if scope == "approvable" {
		excludeID := caller.ID
		resolved.ExcludeRequesterUserID = &excludeID
		filtered := make([]model.QueryAccessRequest, 0)
		var prevLastID uint64
		const maxInternalPages = 50
		for page := 0; page < maxInternalPages && len(filtered) < model.QueryAccessListLimit; page++ {
			batch, err := s.store.List(ctx, resolved, now)
			if err != nil {
				return nil, err
			}
			if len(batch) == 0 {
				break
			}
			for _, item := range batch {
				item.EffectiveStatus = model.ComputeQueryAccessEffectiveStatus(item.Status, item.ExpiresAt, now)
				if item.RequesterUserID == caller.ID || item.Status != model.QueryAccessRequestStatusPending {
					continue
				}
				if item.ApprovalWorkflow != nil && item.ApprovalWorkflow.CurrentStageOrder != nil {
					if item.ApprovalWorkflow.CanApproveCurrentStage {
						filtered = append(filtered, item)
					}
				} else if caller.Role == "admin" {
					filtered = append(filtered, item)
				}
				if len(filtered) >= model.QueryAccessListLimit {
					break
				}
			}
			if len(batch) < model.QueryAccessListLimit || len(filtered) >= model.QueryAccessListLimit {
				break
			}
			last := batch[len(batch)-1]
			if last.ID == 0 || last.ID == prevLastID {
				break
			}
			prevLastID = last.ID
			ts := last.CreatedAt
			id := last.ID
			resolved.CursorCreatedAt = &ts
			resolved.CursorID = &id
		}
		return filtered, nil
	}
	items, err := s.store.List(ctx, resolved, now)
	if err != nil {
		return nil, err
	}
	if items == nil {
		items = []model.QueryAccessRequest{}
	}
	for i := range items {
		items[i].EffectiveStatus = model.ComputeQueryAccessEffectiveStatus(items[i].Status, items[i].ExpiresAt, now)
	}
	return items, nil
}

// Get returns a single query access request visible to caller (requester sees
// own requests; admins see any request within their live AccessScope; eligible
// non-admin workflow stage approvers see pending requests assigned to their stage).
// Foreign or missing request IDs resolve to ErrQueryAccessRequestNotFound.
func (s *QueryAccessRequestService) Get(ctx context.Context, caller AuthenticatedUser, id uint64) (model.QueryAccessRequest, error) {
	if caller.ID == 0 || id == 0 {
		return model.QueryAccessRequest{}, fmt.Errorf("%w: invalid request id", ErrValidationFailed)
	}
	ctx = WithAuthenticatedActor(ctx, caller)
	item, err := s.store.GetByID(ctx, id)
	if err != nil {
		return model.QueryAccessRequest{}, err
	}
	if caller.Role != "admin" && item.RequesterUserID != caller.ID {
		allowed := false
		if item.ApprovalWorkflow != nil {
			if item.ApprovalWorkflow.CanApproveCurrentStage {
				allowed = true
			} else {
				for _, st := range item.ApprovalWorkflow.Steps {
					if st.DecidedByUserID != nil && *st.DecidedByUserID == caller.ID {
						allowed = true
						break
					}
				}
			}
		}
		if !allowed {
			return model.QueryAccessRequest{}, ErrQueryAccessRequestNotFound
		}
	}
	item.EffectiveStatus = model.ComputeQueryAccessEffectiveStatus(item.Status, item.ExpiresAt, s.now())
	return item, nil
}

// Cancel lets the submitting operator cancel their own pending request.
// Foreign or missing request IDs resolve to the same ErrQueryAccessRequestNotFound.
func (s *QueryAccessRequestService) Cancel(ctx context.Context, caller AuthenticatedUser, id uint64) (model.QueryAccessRequest, error) {
	if caller.ID == 0 || id == 0 {
		return model.QueryAccessRequest{}, fmt.Errorf("%w: invalid request id", ErrValidationFailed)
	}
	existing, err := s.store.GetByID(ctx, id)
	if err != nil {
		return model.QueryAccessRequest{}, err
	}
	if existing.RequesterUserID != caller.ID {
		return model.QueryAccessRequest{}, ErrQueryAccessRequestNotFound
	}
	if existing.Status != model.QueryAccessRequestStatusPending {
		return model.QueryAccessRequest{}, ErrQueryAccessRequestConflict
	}

	now := s.now()
	changes := []model.AuditChange{
		{Field: "requestId", Operation: model.AuditChangeAdd, After: existing.ID},
		{Field: "kind", Operation: model.AuditChangeAdd, After: string(existing.Kind)},
		{Field: "status", Operation: model.AuditChangeUpdate, Before: string(model.QueryAccessRequestStatusPending), After: string(model.QueryAccessRequestStatusCanceled)},
	}
	if existing.Kind == model.QueryAccessRequestKindDisclosureReveal {
		changes = appendQueryAccessScopeAuditChanges(changes, existing.DatabaseName, existing.SchemaName, existing.ObjectName, existing.ColumnName)
	}
	if txStore, ok := s.store.(transactionalQueryAccessRequestStore); ok && s.audit != nil {
		updated, err := txStore.CancelWithAudit(ctx, id, caller.ID, existing.TargetResourceID, now, auditEventQueryAccessCanceled, "canceled", changes)
		if err != nil {
			return model.QueryAccessRequest{}, err
		}
		updated.EffectiveStatus = model.ComputeQueryAccessEffectiveStatus(updated.Status, updated.ExpiresAt, now)
		return updated, nil
	}

	updated, err := s.store.Cancel(ctx, id, caller.ID, now)
	if err != nil {
		return model.QueryAccessRequest{}, err
	}
	updated.EffectiveStatus = model.ComputeQueryAccessEffectiveStatus(updated.Status, updated.ExpiresAt, now)

	if err := s.recordAudit(ctx, caller.ID, updated.TargetResourceID, auditEventQueryAccessCanceled, "canceled", changes); err != nil {
		return model.QueryAccessRequest{}, err
	}
	return updated, nil
}

// Approve lets an eligible stage approver or administrator approve another
// operator's pending request with a bounded duration (defaulting to requestedDurationMinutes).
func (s *QueryAccessRequestService) Approve(ctx context.Context, caller AuthenticatedUser, id uint64, input model.QueryAccessRequestApproveInput) (model.QueryAccessRequest, error) {
	if caller.ID == 0 || id == 0 {
		return model.QueryAccessRequest{}, fmt.Errorf("%w: invalid request id", ErrValidationFailed)
	}
	if caller.Role == "viewer" {
		return model.QueryAccessRequest{}, ErrQueryAccessForbidden
	}
	if input.ExpectedStageOrder != nil {
		if *input.ExpectedStageOrder < 1 || *input.ExpectedStageOrder > model.MaxApprovalWorkflowStages {
			return model.QueryAccessRequest{}, fmt.Errorf("%w: expectedStageOrder must be between 1 and %d", ErrValidationFailed, model.MaxApprovalWorkflowStages)
		}
		ctx = WithExpectedApprovalStageOrder(ctx, *input.ExpectedStageOrder)
	}
	if input.ExpectedWorkflowRound != nil {
		if *input.ExpectedWorkflowRound < 1 {
			return model.QueryAccessRequest{}, fmt.Errorf("%w: expectedWorkflowRound must be at least 1", ErrValidationFailed)
		}
		ctx = WithExpectedApprovalWorkflowRound(ctx, *input.ExpectedWorkflowRound)
	}
	decisionNote, err := validateQueryAccessText(input.DecisionNote, "decisionNote", model.QueryAccessMaxDecisionNoteRunes, false)
	if err != nil {
		return model.QueryAccessRequest{}, err
	}
	if input.ApprovedDurationMinutes != nil && !model.IsKnownQueryAccessDuration(*input.ApprovedDurationMinutes) {
		return model.QueryAccessRequest{}, fmt.Errorf("%w: approvedDurationMinutes must be 15, 30, 60, 240, or 1440", ErrValidationFailed)
	}

	ctx = WithAuthenticatedActor(ctx, caller)
	existing, err := s.store.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, ErrQueryAccessRequestNotFound) && caller.Role != "admin" {
			return model.QueryAccessRequest{}, ErrQueryAccessForbidden
		}
		return model.QueryAccessRequest{}, err
	}
	hasActiveWF := existing.ApprovalWorkflow != nil && existing.ApprovalWorkflow.CurrentStageOrder != nil
	if !hasActiveWF && caller.Role != "admin" {
		return model.QueryAccessRequest{}, ErrQueryAccessForbidden
	}
	if existing.RequesterUserID == caller.ID {
		return model.QueryAccessRequest{}, ErrQueryAccessSelfApprovalForbidden
	}
	var resolvedEnvTier *string
	if tierStore, ok := s.store.(queryTargetTierStore); ok {
		exists, envTier, err := tierStore.GetQueryTargetTier(ctx, existing.TargetResourceID)
		if err != nil {
			return model.QueryAccessRequest{}, err
		}
		if !exists {
			return model.QueryAccessRequest{}, ErrQueryAccessRequestNotFound
		}
		resolvedEnvTier = envTier
		if err := RequireMFAForProductionTier(ctx, envTier); err != nil {
			return model.QueryAccessRequest{}, err
		}
	}
	if existing.Status != model.QueryAccessRequestStatusPending {
		return model.QueryAccessRequest{}, ErrQueryAccessRequestConflict
	}
	if !hasActiveWF {
		if input.ExpectedStageOrder != nil || input.ExpectedWorkflowRound != nil {
			return model.QueryAccessRequest{}, ErrQueryAccessRequestConflict
		}
	} else {
		if input.ExpectedStageOrder != nil && *existing.ApprovalWorkflow.CurrentStageOrder != *input.ExpectedStageOrder {
			return model.QueryAccessRequest{}, ErrQueryAccessRequestConflict
		}
		if input.ExpectedWorkflowRound != nil && existing.ApprovalWorkflow.WorkflowRound != uint32(*input.ExpectedWorkflowRound) {
			return model.QueryAccessRequest{}, ErrQueryAccessRequestConflict
		}
		if !existing.ApprovalWorkflow.CanApproveCurrentStage {
			switch existing.ApprovalWorkflow.CannotApproveReason {
			case "self_approval_forbidden", "already_approved_prior_stage":
				return model.QueryAccessRequest{}, ErrQueryAccessSelfApprovalForbidden
			case "mfa_required":
				return model.QueryAccessRequest{}, ErrMFAEnrollmentRequired
			default:
				return model.QueryAccessRequest{}, ErrQueryAccessForbidden
			}
		}
	}

	duration := existing.RequestedDurationMinutes
	if input.ApprovedDurationMinutes != nil {
		duration = *input.ApprovedDurationMinutes
	}
	if existing.Kind == model.QueryAccessRequestKindDisclosureReveal {
		if !model.IsAllowedDisclosureRevealDuration(duration) {
			return model.QueryAccessRequest{}, fmt.Errorf("%w: approvedDurationMinutes for disclosure_reveal must be 15, 30, 60, or 240", ErrValidationFailed)
		}
		if duration > existing.RequestedDurationMinutes {
			return model.QueryAccessRequest{}, fmt.Errorf("%w: approvedDurationMinutes cannot exceed requestedDurationMinutes for disclosure_reveal", ErrValidationFailed)
		}
	} else {
		if !model.IsAllowedQueryAccessDuration(duration) {
			return model.QueryAccessRequest{}, fmt.Errorf("%w: approvedDurationMinutes must be 60, 240, or 1440", ErrValidationFailed)
		}
		if duration > existing.RequestedDurationMinutes {
			return model.QueryAccessRequest{}, fmt.Errorf("%w: approvedDurationMinutes cannot exceed requestedDurationMinutes", ErrValidationFailed)
		}
	}
	approvedAt := s.now()
	expiresAt := approvedAt.Add(time.Duration(duration) * time.Minute)

	changes := []model.AuditChange{
		{Field: "requestId", Operation: model.AuditChangeAdd, After: existing.ID},
		{Field: "kind", Operation: model.AuditChangeAdd, After: string(existing.Kind)},
		{Field: "requesterUserId", Operation: model.AuditChangeAdd, After: existing.RequesterUserID},
		{Field: "status", Operation: model.AuditChangeUpdate, Before: string(model.QueryAccessRequestStatusPending), After: string(model.QueryAccessRequestStatusApproved)},
		{Field: "approvedDurationMinutes", Operation: model.AuditChangeAdd, After: duration},
		{Field: "expiresAt", Operation: model.AuditChangeAdd, After: expiresAt.UTC().Format(time.RFC3339)},
	}
	if existing.Kind == model.QueryAccessRequestKindDisclosureReveal {
		changes = appendQueryAccessScopeAuditChanges(changes, existing.DatabaseName, existing.SchemaName, existing.ObjectName, existing.ColumnName)
	}
	if decisionNote != "" {
		changes = append(changes, model.AuditChange{Field: "decisionNote", Operation: model.AuditChangeAdd, After: decisionNote})
	}
	if txStore, ok := s.store.(transactionalQueryAccessRequestStore); ok && s.audit != nil {
		updated, err := txStore.ApproveWithAudit(ctx, id, caller.ID, existing.TargetResourceID, duration, decisionNote, approvedAt, expiresAt, auditEventQueryAccessApproved, "approved", changes)
		if err != nil {
			return model.QueryAccessRequest{}, err
		}
		updated.EffectiveStatus = model.ComputeQueryAccessEffectiveStatus(updated.Status, updated.ExpiresAt, approvedAt)
		if updated.Status == model.QueryAccessRequestStatusPending {
			s.emitWebhook(model.WebhookEventQueryAccessSubmitted, caller.ID, updated, resolvedEnvTier)
		} else {
			s.emitWebhook(model.WebhookEventQueryAccessApproved, caller.ID, updated, resolvedEnvTier)
		}
		return updated, nil
	}

	updated, err := s.store.Approve(ctx, id, caller.ID, duration, decisionNote, approvedAt, expiresAt)
	if err != nil {
		return model.QueryAccessRequest{}, err
	}
	updated.EffectiveStatus = model.ComputeQueryAccessEffectiveStatus(updated.Status, updated.ExpiresAt, approvedAt)

	if err := s.recordAudit(ctx, caller.ID, updated.TargetResourceID, auditEventQueryAccessApproved, "approved", changes); err != nil {
		return model.QueryAccessRequest{}, err
	}
	s.emitWebhook(model.WebhookEventQueryAccessApproved, caller.ID, updated, resolvedEnvTier)
	return updated, nil
}

// Reject lets an eligible stage approver or administrator reject another
// operator's pending request with a mandatory decision note.
func (s *QueryAccessRequestService) Reject(ctx context.Context, caller AuthenticatedUser, id uint64, input model.QueryAccessRequestRejectInput) (model.QueryAccessRequest, error) {
	if caller.ID == 0 || id == 0 {
		return model.QueryAccessRequest{}, fmt.Errorf("%w: invalid request id", ErrValidationFailed)
	}
	if caller.Role == "viewer" {
		return model.QueryAccessRequest{}, ErrQueryAccessForbidden
	}
	if input.ExpectedStageOrder != nil {
		if *input.ExpectedStageOrder < 1 || *input.ExpectedStageOrder > model.MaxApprovalWorkflowStages {
			return model.QueryAccessRequest{}, fmt.Errorf("%w: expectedStageOrder must be between 1 and %d", ErrValidationFailed, model.MaxApprovalWorkflowStages)
		}
		ctx = WithExpectedApprovalStageOrder(ctx, *input.ExpectedStageOrder)
	}
	if input.ExpectedWorkflowRound != nil {
		if *input.ExpectedWorkflowRound < 1 {
			return model.QueryAccessRequest{}, fmt.Errorf("%w: expectedWorkflowRound must be at least 1", ErrValidationFailed)
		}
		ctx = WithExpectedApprovalWorkflowRound(ctx, *input.ExpectedWorkflowRound)
	}
	decisionNote, err := validateQueryAccessText(input.DecisionNote, "decisionNote", model.QueryAccessMaxDecisionNoteRunes, true)
	if err != nil {
		return model.QueryAccessRequest{}, err
	}

	ctx = WithAuthenticatedActor(ctx, caller)
	existing, err := s.store.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, ErrQueryAccessRequestNotFound) && caller.Role != "admin" {
			return model.QueryAccessRequest{}, ErrQueryAccessForbidden
		}
		return model.QueryAccessRequest{}, err
	}
	hasActiveWF := existing.ApprovalWorkflow != nil && existing.ApprovalWorkflow.CurrentStageOrder != nil
	if !hasActiveWF && caller.Role != "admin" {
		return model.QueryAccessRequest{}, ErrQueryAccessForbidden
	}
	if existing.RequesterUserID == caller.ID {
		return model.QueryAccessRequest{}, ErrQueryAccessSelfApprovalForbidden
	}
	if tierStore, ok := s.store.(queryTargetTierStore); ok {
		exists, envTier, err := tierStore.GetQueryTargetTier(ctx, existing.TargetResourceID)
		if err != nil {
			return model.QueryAccessRequest{}, err
		}
		if !exists {
			return model.QueryAccessRequest{}, ErrQueryAccessRequestNotFound
		}
		if err := RequireMFAForProductionTier(ctx, envTier); err != nil {
			return model.QueryAccessRequest{}, err
		}
	}
	if existing.Status != model.QueryAccessRequestStatusPending {
		return model.QueryAccessRequest{}, ErrQueryAccessRequestConflict
	}
	if !hasActiveWF {
		if input.ExpectedStageOrder != nil || input.ExpectedWorkflowRound != nil {
			return model.QueryAccessRequest{}, ErrQueryAccessRequestConflict
		}
	} else {
		if input.ExpectedStageOrder != nil && *existing.ApprovalWorkflow.CurrentStageOrder != *input.ExpectedStageOrder {
			return model.QueryAccessRequest{}, ErrQueryAccessRequestConflict
		}
		if input.ExpectedWorkflowRound != nil && existing.ApprovalWorkflow.WorkflowRound != uint32(*input.ExpectedWorkflowRound) {
			return model.QueryAccessRequest{}, ErrQueryAccessRequestConflict
		}
		if !existing.ApprovalWorkflow.CanApproveCurrentStage {
			switch existing.ApprovalWorkflow.CannotApproveReason {
			case "self_approval_forbidden", "already_approved_prior_stage":
				return model.QueryAccessRequest{}, ErrQueryAccessSelfApprovalForbidden
			case "mfa_required":
				return model.QueryAccessRequest{}, ErrMFAEnrollmentRequired
			default:
				return model.QueryAccessRequest{}, ErrQueryAccessForbidden
			}
		}
	}

	now := s.now()
	changes := []model.AuditChange{
		{Field: "requestId", Operation: model.AuditChangeAdd, After: existing.ID},
		{Field: "kind", Operation: model.AuditChangeAdd, After: string(existing.Kind)},
		{Field: "requesterUserId", Operation: model.AuditChangeAdd, After: existing.RequesterUserID},
		{Field: "status", Operation: model.AuditChangeUpdate, Before: string(model.QueryAccessRequestStatusPending), After: string(model.QueryAccessRequestStatusRejected)},
		{Field: "decisionNote", Operation: model.AuditChangeAdd, After: decisionNote},
	}
	if existing.Kind == model.QueryAccessRequestKindDisclosureReveal {
		changes = appendQueryAccessScopeAuditChanges(changes, existing.DatabaseName, existing.SchemaName, existing.ObjectName, existing.ColumnName)
	}
	if txStore, ok := s.store.(transactionalQueryAccessRequestStore); ok && s.audit != nil {
		updated, err := txStore.RejectWithAudit(ctx, id, caller.ID, existing.TargetResourceID, decisionNote, now, auditEventQueryAccessRejected, "rejected", changes)
		if err != nil {
			return model.QueryAccessRequest{}, err
		}
		updated.EffectiveStatus = model.ComputeQueryAccessEffectiveStatus(updated.Status, updated.ExpiresAt, now)
		s.emitWebhook(model.WebhookEventQueryAccessRejected, caller.ID, updated, nil)
		return updated, nil
	}

	updated, err := s.store.Reject(ctx, id, caller.ID, decisionNote, now)
	if err != nil {
		return model.QueryAccessRequest{}, err
	}
	updated.EffectiveStatus = model.ComputeQueryAccessEffectiveStatus(updated.Status, updated.ExpiresAt, now)

	if err := s.recordAudit(ctx, caller.ID, updated.TargetResourceID, auditEventQueryAccessRejected, "rejected", changes); err != nil {
		return model.QueryAccessRequest{}, err
	}
	s.emitWebhook(model.WebhookEventQueryAccessRejected, caller.ID, updated, nil)
	return updated, nil
}

// Revoke lets an administrator revoke any currently active approved grant.
func (s *QueryAccessRequestService) Revoke(ctx context.Context, caller AuthenticatedUser, id uint64, input model.QueryAccessRequestRevokeInput) (model.QueryAccessRequest, error) {
	if caller.ID == 0 || id == 0 {
		return model.QueryAccessRequest{}, fmt.Errorf("%w: invalid request id", ErrValidationFailed)
	}
	if caller.Role != "admin" {
		return model.QueryAccessRequest{}, ErrQueryAccessForbidden
	}
	decisionNote, err := validateQueryAccessText(input.DecisionNote, "decisionNote", model.QueryAccessMaxDecisionNoteRunes, false)
	if err != nil {
		return model.QueryAccessRequest{}, err
	}

	existing, err := s.store.GetByID(ctx, id)
	if err != nil {
		return model.QueryAccessRequest{}, err
	}
	if tierStore, ok := s.store.(queryTargetTierStore); ok {
		exists, envTier, err := tierStore.GetQueryTargetTier(ctx, existing.TargetResourceID)
		if err != nil {
			return model.QueryAccessRequest{}, err
		}
		if !exists {
			return model.QueryAccessRequest{}, ErrQueryAccessRequestNotFound
		}
		if err := RequireMFAForProductionTier(ctx, envTier); err != nil {
			return model.QueryAccessRequest{}, err
		}
	}
	now := s.now()
	if existing.Status != model.QueryAccessRequestStatusApproved || existing.ExpiresAt == nil || !existing.ExpiresAt.After(now) {
		return model.QueryAccessRequest{}, ErrQueryAccessRequestConflict
	}

	changes := []model.AuditChange{
		{Field: "requestId", Operation: model.AuditChangeAdd, After: existing.ID},
		{Field: "kind", Operation: model.AuditChangeAdd, After: string(existing.Kind)},
		{Field: "requesterUserId", Operation: model.AuditChangeAdd, After: existing.RequesterUserID},
		{Field: "status", Operation: model.AuditChangeUpdate, Before: string(model.QueryAccessRequestStatusApproved), After: string(model.QueryAccessRequestStatusRevoked)},
	}
	if existing.Kind == model.QueryAccessRequestKindDisclosureReveal {
		changes = appendQueryAccessScopeAuditChanges(changes, existing.DatabaseName, existing.SchemaName, existing.ObjectName, existing.ColumnName)
	}
	if decisionNote != "" {
		changes = append(changes, model.AuditChange{Field: "decisionNote", Operation: model.AuditChangeAdd, After: decisionNote})
	}
	if txStore, ok := s.store.(transactionalQueryAccessRequestStore); ok && s.audit != nil {
		updated, err := txStore.RevokeWithAudit(ctx, id, caller.ID, existing.TargetResourceID, decisionNote, now, auditEventQueryAccessRevoked, "revoked", changes)
		if err != nil {
			return model.QueryAccessRequest{}, err
		}
		updated.EffectiveStatus = model.ComputeQueryAccessEffectiveStatus(updated.Status, updated.ExpiresAt, now)
		s.emitWebhook(model.WebhookEventQueryAccessRevoked, caller.ID, updated, nil)
		return updated, nil
	}

	updated, err := s.store.Revoke(ctx, id, caller.ID, decisionNote, now)
	if err != nil {
		return model.QueryAccessRequest{}, err
	}
	updated.EffectiveStatus = model.ComputeQueryAccessEffectiveStatus(updated.Status, updated.ExpiresAt, now)

	if err := s.recordAudit(ctx, caller.ID, updated.TargetResourceID, auditEventQueryAccessRevoked, "revoked", changes); err != nil {
		return model.QueryAccessRequest{}, err
	}
	s.emitWebhook(model.WebhookEventQueryAccessRevoked, caller.ID, updated, nil)
	return updated, nil
}

// ApplyActiveGrants annotates QueryTarget.Governance with the caller's live
// target_access and export_exception grants in a single batched query. It never
// modifies AvailableActions, read-only guards, or disclosure policy checks.
func (s *QueryAccessRequestService) ApplyActiveGrants(ctx context.Context, items []model.QueryTarget, callerUserID uint64) {
	if s == nil || s.store == nil || len(items) == 0 || callerUserID == 0 {
		return
	}
	targetIDs := make([]uint64, 0, len(items))
	for i := range items {
		if items[i].ResourceID != 0 {
			targetIDs = append(targetIDs, items[i].ResourceID)
		}
	}
	if len(targetIDs) == 0 {
		return
	}
	now := s.now()
	grantsByTarget, err := s.store.ListActiveGrantsForTargets(ctx, callerUserID, targetIDs, now)
	if err != nil || len(grantsByTarget) == 0 {
		return
	}
	for i := range items {
		grants := grantsByTarget[items[i].ResourceID]
		for _, g := range grants {
			if !g.ExpiresAt.After(now) {
				continue
			}
			summary := g
			switch g.Kind {
			case model.QueryAccessRequestKindTargetAccess:
				if items[i].Governance.ActiveAccessGrant == nil {
					items[i].Governance.ActiveAccessGrant = &summary
				}
			case model.QueryAccessRequestKindExportException:
				if items[i].Governance.ActiveExportGrant == nil {
					items[i].Governance.ActiveExportGrant = &summary
				}
			}
		}
	}
}

func (s *QueryAccessRequestService) recordAudit(ctx context.Context, actorUserID, targetResourceID uint64, eventType, result string, changes []model.AuditChange) error {
	if s.audit == nil {
		return nil
	}
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), evidencePersistenceWindow)
	defer cancel()
	return s.audit.InsertAuditEventWithChanges(auditCtx, actorUserID, targetResourceID, eventType, result, changes)
}

func validateQueryAccessText(value, field string, maxRunes int, required bool) (string, error) {
	if !utf8.ValidString(value) {
		return "", fmt.Errorf("%w: %s must be valid UTF-8", ErrValidationFailed, field)
	}
	if strings.ContainsRune(value, 0) {
		return "", fmt.Errorf("%w: %s must not contain NUL bytes", ErrValidationFailed, field)
	}
	trimmed := strings.TrimSpace(value)
	if required && trimmed == "" {
		return "", fmt.Errorf("%w: %s is required", ErrValidationFailed, field)
	}
	if utf8.RuneCountInString(trimmed) > maxRunes {
		return "", fmt.Errorf("%w: %s must not exceed %d characters", ErrValidationFailed, field, maxRunes)
	}
	return trimmed, nil
}

func validateDisclosureRevealIdentifier(value, field string, required bool) (string, error) {
	if !utf8.ValidString(value) {
		return "", fmt.Errorf("%w: %s must be valid UTF-8", ErrValidationFailed, field)
	}
	if err := model.ValidateIdentifierShape(field, value, required); err != nil {
		return "", fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if required && strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("%w: %s is required", ErrValidationFailed, field)
	}
	return value, nil
}

func appendQueryAccessScopeAuditChanges(changes []model.AuditChange, databaseName, schemaName, objectName, columnName string) []model.AuditChange {
	if databaseName != "" {
		changes = append(changes, model.AuditChange{Field: "databaseName", Operation: model.AuditChangeAdd, After: databaseName})
	}
	if schemaName != "" {
		changes = append(changes, model.AuditChange{Field: "schemaName", Operation: model.AuditChangeAdd, After: schemaName})
	}
	if objectName != "" {
		changes = append(changes, model.AuditChange{Field: "objectName", Operation: model.AuditChangeAdd, After: objectName})
	}
	if columnName != "" {
		changes = append(changes, model.AuditChange{Field: "columnName", Operation: model.AuditChangeAdd, After: columnName})
	}
	return changes
}

func (s *QueryAccessRequestService) resolveQueryTargetInfo(ctx context.Context, targetResourceID uint64) (bool, string, *string, error) {
	if infoStore, ok := s.store.(queryTargetInfoStore); ok {
		return infoStore.GetQueryTargetInfo(ctx, targetResourceID)
	}
	if tierStore, ok := s.store.(queryTargetTierStore); ok {
		exists, tier, err := tierStore.GetQueryTargetTier(ctx, targetResourceID)
		return exists, "", tier, err
	}
	exists, err := s.store.HasQueryTarget(ctx, targetResourceID)
	return exists, "", nil, err
}

func (s *QueryAccessRequestService) lookupDisclosurePolicyMode(ctx context.Context, targetResourceID uint64, database, schema, object, column string) (model.ResultDisclosureMode, bool, error) {
	if s.disclosurePolicies != nil {
		policy, err := s.disclosurePolicies.GetByScope(ctx, targetResourceID, database, schema, object, column)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return "", false, nil
			}
			return "", false, err
		}
		return policy.Mode, true, nil
	}
	if lookupStore, ok := s.store.(disclosurePolicyModeLookupStore); ok {
		return lookupStore.LookupDisclosurePolicyMode(ctx, targetResourceID, database, schema, object, column)
	}
	return "", false, fmt.Errorf("%w: disclosure policy verification unavailable", ErrValidationFailed)
}

func (s *QueryAccessRequestService) hasPendingDisclosureReveal(ctx context.Context, requesterUserID, targetResourceID uint64, database, schema, object, column string) (bool, error) {
	if pendingStore, ok := s.store.(pendingDisclosureRevealStore); ok {
		return pendingStore.HasPendingDisclosureReveal(ctx, requesterUserID, targetResourceID, database, schema, object, column)
	}
	uid := requesterUserID
	tid := targetResourceID
	items, err := s.store.List(ctx, model.QueryAccessRequestListFilter{
		RequesterUserID:  &uid,
		Status:           string(model.QueryAccessRequestStatusPending),
		Kind:             model.QueryAccessRequestKindDisclosureReveal,
		TargetResourceID: &tid,
	}, s.now())
	if err != nil {
		return false, err
	}
	for _, item := range items {
		if item.DatabaseName == database &&
			item.SchemaName == schema &&
			item.ObjectName == object &&
			item.ColumnName == column {
			return true, nil
		}
	}
	return false, nil
}

func isValidQueryAccessStatusFilter(status string) bool {
	switch status {
	case string(model.QueryAccessRequestStatusPending),
		string(model.QueryAccessRequestStatusApproved),
		string(model.QueryAccessRequestEffectiveStatusActive),
		string(model.QueryAccessRequestEffectiveStatusExpired),
		string(model.QueryAccessRequestStatusRejected),
		string(model.QueryAccessRequestStatusRevoked),
		string(model.QueryAccessRequestStatusCanceled):
		return true
	default:
		return false
	}
}
