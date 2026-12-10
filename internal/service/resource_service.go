// Package service provides business logic for resource reads, writes, and typed profile assembly.
package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/fan/controlhub/internal/model"
)

var (
	ErrResourceNotFound                   = errors.New("resource not found")
	ErrResourceConflict                   = errors.New("resource conflict")
	ErrResourceNameConflict               = fmt.Errorf("%w: name already exists for this environment and resource type", ErrResourceConflict)
	ErrResourceAliasConflict              = fmt.Errorf("%w: alias already exists in this environment", ErrResourceConflict)
	ErrResourceExternalIdentifierConflict = fmt.Errorf("%w: external identifier already exists", ErrResourceConflict)
	ErrResourceArchived                   = errors.New("resource archived")
	ErrProfileNotSupported                = errors.New("resource type does not support profiles")
	ErrEnvironmentNotFound                = errors.New("environment not found")
	ErrOwnerNotFound                      = errors.New("owner not found")
	ErrValidationFailed                   = errors.New("validation failed")
	ErrBulkResourceMutationConflict       = errors.New("bulk resource mutation conflict")
)

type ResourceRepository interface {
	ListResources(ctx context.Context, q model.ResourceListQuery) ([]model.Resource, int, error)
	GetResource(id uint64) (*model.Resource, error)
	GetResourceProfile(id uint64) (*model.ResourceProfileResponse, error)
	GetResourceProfiles(ctx context.Context, ids []uint64) (map[uint64]map[string]any, error)
	CreateResource(ctx context.Context, input model.ResourceCreateInput) (*model.Resource, error)
	// CreateResourceWithProfile inserts the resource and its initial profile in
	// one transaction (all-or-nothing); repositories that cannot run both writes
	// in a single transaction must still fail the create when the profile write
	// fails rather than silently dropping it.
	CreateResourceWithProfile(ctx context.Context, input model.ResourceCreateInput, profile map[string]any) (*model.Resource, error)
	UpdateResource(ctx context.Context, id uint64, input model.ResourceUpdateInput) (*model.Resource, error)
	ArchiveResource(ctx context.Context, id uint64, reason string) (*model.Resource, error)
	UnarchiveResource(ctx context.Context, id uint64) (*model.Resource, error)
	EnvironmentExists(ctx context.Context, id uint64) (bool, error)
	OwnerExists(ctx context.Context, id uint64) (bool, error)
}

type cachedServiceOverview struct {
	summary    *model.OverviewSummary
	validUntil time.Time
}

type cachedServiceList struct {
	items      []model.Resource
	total      int
	validUntil time.Time
}

const (
	serviceOverviewCacheTTL = 5 * time.Second
	serviceListCacheMaxSize = 64
)

type ResourceService struct {
	repo           ResourceRepository
	relationReader completenessRelationReader

	readModelVersion func() uint64
	overviewMu       sync.RWMutex
	overviewVersion  uint64
	overviewCache    map[uint64]cachedServiceOverview
	listVersion      uint64
	listCache        map[string]cachedServiceList
}

// WithReadModelVersion enables epoch-invalidated caching of the post-completeness
// OverviewSummary response. Any read-model mutation advances the version and
// invalidates cached entries immediately.
func (s *ResourceService) WithReadModelVersion(versionFn func() uint64) *ResourceService {
	s.readModelVersion = versionFn
	return s
}

func cloneServiceOverview(src *model.OverviewSummary) *model.OverviewSummary {
	if src == nil {
		return nil
	}
	cp := *src
	cp.AttentionResources = make([]model.Resource, len(src.AttentionResources))
	copy(cp.AttentionResources, src.AttentionResources)
	cp.Environments = make([]model.Environment, len(src.Environments))
	copy(cp.Environments, src.Environments)
	cp.Owners = make([]model.Owner, len(src.Owners))
	copy(cp.Owners, src.Owners)
	return &cp
}

type completenessRelationReader interface {
	ListRelationsByResourceIDs(ids []uint64) ([]model.ResourceRelation, error)
}

type inventoryAuditResourceRepository interface {
	CreateResourceWithAudit(ctx context.Context, input model.ResourceCreateInput, profile map[string]any, actorUserID uint64, eventType string) (*model.Resource, error)
	UpdateResourceWithAudit(ctx context.Context, id uint64, input model.ResourceUpdateInput, actorUserID uint64, eventType string) (*model.Resource, error)
	ArchiveResourceWithAudit(ctx context.Context, id uint64, reason string, actorUserID uint64, eventType string) (*model.Resource, error)
	UnarchiveResourceWithAudit(ctx context.Context, id uint64, actorUserID uint64, eventType string) (*model.Resource, error)
}

type healthObservationRepository interface {
	UpsertHealthObservation(ctx context.Context, resourceID uint64, observation model.HealthObservation) error
}

type effectiveValueRepository interface {
	GetEffectiveValues(ctx context.Context, resourceID uint64) (map[string]model.EffectiveValue, error)
	SetManualOverrideWithAudit(ctx context.Context, resourceID uint64, field string, value any, expectedVersion, actorUserID uint64) (uint64, error)
	ClearManualOverrideWithAudit(ctx context.Context, resourceID uint64, field string, expectedVersion, actorUserID uint64) error
}

type overviewSummaryRepository interface {
	GetOverviewSummary(ctx context.Context, environmentID *uint64) (*model.OverviewSummary, error)
}

func NewResourceService(repo ResourceRepository, relationReader completenessRelationReader) *ResourceService {
	return &ResourceService{repo: repo, relationReader: relationReader}
}

func (s *ResourceService) PreviewBulkResourceMutation(ctx context.Context, request BulkResourceMutationRequest) (BulkResourcePreview, error) {
	repo, ok := s.repo.(interface {
		PreviewBulkResourceMutation(context.Context, BulkResourceMutationRequest) (BulkResourcePreview, error)
	})
	if !ok {
		return BulkResourcePreview{}, errors.New("bulk resource mutation repository is required")
	}
	return repo.PreviewBulkResourceMutation(ctx, request)
}

func (s *ResourceService) ConfirmBulkResourceMutation(ctx context.Context, request BulkResourceMutationRequest, reviewedFingerprint string, actorUserID uint64) (BulkResourcePreview, error) {
	repo, ok := s.repo.(interface {
		ConfirmBulkResourceMutation(context.Context, BulkResourceMutationRequest, string, uint64) (BulkResourcePreview, error)
	})
	if !ok {
		return BulkResourcePreview{}, errors.New("bulk resource mutation repository is required")
	}
	return repo.ConfirmBulkResourceMutation(ctx, request, reviewedFingerprint, actorUserID)
}

func resourceListCacheKey(q model.ResourceListQuery) string {
	var b strings.Builder
	fmt.Fprintf(&b, "p=%d&ps=%d&q=%s&arch=%t&aonly=%t", q.Page, q.PageSize, q.Query, q.IncludeArchived, q.ArchivedOnly)
	if q.OwnerID != nil {
		fmt.Fprintf(&b, "&o=%d", *q.OwnerID)
	}
	for _, id := range q.IDs {
		fmt.Fprintf(&b, "&id=%d", id)
	}
	for _, v := range q.ResourceTypes {
		fmt.Fprintf(&b, "&rt=%s", v)
	}
	for _, v := range q.ResourceSubtypes {
		fmt.Fprintf(&b, "&rs=%s", v)
	}
	for _, v := range q.EnvironmentIDs {
		fmt.Fprintf(&b, "&e=%d", v)
	}
	for _, v := range q.LifecycleStatus {
		fmt.Fprintf(&b, "&ls=%s", v)
	}
	for _, v := range q.HealthStatuses {
		fmt.Fprintf(&b, "&hs=%s", v)
	}
	for _, lf := range q.LabelFilters {
		fmt.Fprintf(&b, "&l=%s=%s", lf.Key, lf.Value)
	}
	return b.String()
}

func isRestrictedScopeContext(ctx context.Context) bool {
	scope, ok := model.AccessScopeFromContext(ctx)
	return ok && !scope.Unrestricted
}

func (s *ResourceService) List(ctx context.Context, q model.ResourceListQuery) ([]model.Resource, *model.PageInfo, error) {
	restrictedScope := isRestrictedScopeContext(ctx)
	var (
		cacheKey string
		curVer   uint64
	)
	if s.readModelVersion != nil && !restrictedScope {
		curVer = s.readModelVersion()
		if curVer > 0 {
			cacheKey = resourceListCacheKey(q)
			s.overviewMu.RLock()
			if s.listVersion == curVer {
				if entry, ok := s.listCache[cacheKey]; ok && time.Now().Before(entry.validUntil) {
					items := make([]model.Resource, len(entry.items))
					copy(items, entry.items)
					total := entry.total
					s.overviewMu.RUnlock()
					pageInfo := model.NewPageInfo(q.Page, q.PageSize, total)
					return items, &pageInfo, nil
				}
			}
			s.overviewMu.RUnlock()
		}
	}

	items, total, err := s.repo.ListResources(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	if err := s.attachCompleteness(ctx, items); err != nil {
		return nil, nil, err
	}

	if s.readModelVersion != nil && !restrictedScope {
		afterVer := s.readModelVersion()
		if afterVer > 0 && (curVer == 0 || afterVer == curVer) {
			if cacheKey == "" {
				cacheKey = resourceListCacheKey(q)
			}
			cp := make([]model.Resource, len(items))
			copy(cp, items)
			s.overviewMu.Lock()
			if s.listVersion != afterVer || s.listCache == nil {
				s.listVersion = afterVer
				s.listCache = make(map[string]cachedServiceList)
			}
			if len(s.listCache) >= serviceListCacheMaxSize {
				// Bound memory simply by resetting when full; hot working set refills in 1 call.
				s.listCache = make(map[string]cachedServiceList)
			}
			s.listCache[cacheKey] = cachedServiceList{
				items:      cp,
				total:      total,
				validUntil: time.Now().Add(serviceOverviewCacheTTL),
			}
			s.overviewMu.Unlock()
		}
	}

	pageInfo := model.NewPageInfo(q.Page, q.PageSize, total)
	return items, &pageInfo, nil
}

// GetOverviewSummary returns server-aggregated overview posture metrics,
// missing collector health guidance, and actionable attention resources.
func (s *ResourceService) GetOverviewSummary(ctx context.Context, environmentID *uint64) (*model.OverviewSummary, error) {
	restrictedScope := isRestrictedScopeContext(ctx)
	var envKey uint64
	if environmentID != nil {
		envKey = *environmentID
	}
	var curVer uint64
	if s.readModelVersion != nil && !restrictedScope {
		curVer = s.readModelVersion()
		if curVer > 0 {
			s.overviewMu.RLock()
			if s.overviewVersion == curVer {
				if entry, ok := s.overviewCache[envKey]; ok && time.Now().Before(entry.validUntil) {
					cp := cloneServiceOverview(entry.summary)
					s.overviewMu.RUnlock()
					return cp, nil
				}
			}
			s.overviewMu.RUnlock()
		}
	}

	if repo, ok := s.repo.(overviewSummaryRepository); ok {
		summary, err := repo.GetOverviewSummary(ctx, environmentID)
		if err != nil {
			return nil, err
		}
		if summary.AttentionResources == nil {
			summary.AttentionResources = []model.Resource{}
		}
		if err := s.attachCompleteness(ctx, summary.AttentionResources); err != nil {
			return nil, err
		}
		if s.readModelVersion != nil && !restrictedScope {
			afterVer := s.readModelVersion()
			if afterVer > 0 && (curVer == 0 || afterVer == curVer) {
				s.overviewMu.Lock()
				if s.overviewVersion != afterVer || s.overviewCache == nil {
					s.overviewVersion = afterVer
					s.overviewCache = make(map[uint64]cachedServiceOverview)
				}
				s.overviewCache[envKey] = cachedServiceOverview{
					summary:    cloneServiceOverview(summary),
					validUntil: time.Now().Add(serviceOverviewCacheTTL),
				}
				s.overviewMu.Unlock()
			}
		}
		return summary, nil
	}

	// Fallback for lightweight in-memory test repositories that only implement
	// ResourceRepository.ListResources.
	q := model.ResourceListQuery{Page: 1, PageSize: model.MaxPageSize}
	if environmentID != nil {
		q.EnvironmentIDs = []uint64{*environmentID}
	}
	metrics := model.OverviewMetrics{}
	hasMissingHealth := false
	attention := make([]model.Resource, 0)
	for {
		items, total, err := s.repo.ListResources(ctx, q)
		if err != nil {
			return nil, err
		}
		metrics.Total = total
		for _, item := range items {
			switch item.HealthStatus {
			case string(model.HealthStatusCritical):
				metrics.Critical++
			case string(model.HealthStatusWarning):
				metrics.Warning++
			}
			if !hasMissingHealth && model.IsMissingCollectorHealthObservation(item.HealthStatus, item.LifecycleStatus) {
				hasMissingHealth = true
			}
			if model.IsActionableOverviewResource(item) {
				attention = append(attention, item)
			}
		}
		if len(items) == 0 || q.Page*q.PageSize >= total {
			break
		}
		q.Page++
	}
	if err := s.attachCompleteness(ctx, attention); err != nil {
		return nil, err
	}
	metrics.Pending = len(attention)
	return &model.OverviewSummary{
		Metrics:                     metrics,
		HasMissingHealthObservation: hasMissingHealth,
		AttentionResources:          attention,
		Environments:                []model.Environment{},
		Owners:                      []model.Owner{},
	}, nil
}

func (s *ResourceService) Get(id uint64) (*model.Resource, error) {
	return s.GetContext(context.Background(), id)
}

func (s *ResourceService) GetContext(ctx context.Context, id uint64) (*model.Resource, error) {
	var (
		item *model.Resource
		err  error
	)
	if ctxRepo, ok := s.repo.(interface {
		GetResourceContext(context.Context, uint64) (*model.Resource, error)
	}); ok {
		item, err = ctxRepo.GetResourceContext(ctx, id)
	} else {
		item, err = s.repo.GetResource(id)
	}
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, ErrResourceNotFound
	}
	if scope, ok := model.AccessScopeFromContext(ctx); ok && !scope.Unrestricted && !scope.Allows(item.EnvironmentID, item.OwnerID) {
		return nil, ErrResourceNotFound
	}
	items := []model.Resource{*item}
	if err := s.attachCompleteness(ctx, items); err != nil {
		return nil, err
	}
	*item = items[0]
	return item, nil
}

func (s *ResourceService) attachCompleteness(ctx context.Context, items []model.Resource) error {
	if len(items) == 0 {
		return nil
	}

	ids := make([]uint64, len(items))
	for i := range items {
		ids[i] = items[i].ID
	}
	profiles, err := s.repo.GetResourceProfiles(ctx, ids)
	if err != nil {
		return err
	}
	relationsByResourceID := make(map[uint64][]model.ResourceRelationView, len(items))
	var relations []model.ResourceRelation
	if ctxReader, ok := s.relationReader.(interface {
		ListRelationsByResourceIDsContext(context.Context, []uint64) ([]model.ResourceRelation, error)
	}); ok {
		relations, err = ctxReader.ListRelationsByResourceIDsContext(ctx, ids)
	} else {
		relations, err = s.relationReader.ListRelationsByResourceIDs(ids)
	}
	if err != nil {
		return err
	}
	for _, relation := range relations {
		view := model.ResourceRelationView{FromResourceID: relation.FromResourceID, ToResourceID: relation.ToResourceID, RelationType: relation.RelationType}
		relationsByResourceID[relation.FromResourceID] = append(relationsByResourceID[relation.FromResourceID], view)
		relationsByResourceID[relation.ToResourceID] = append(relationsByResourceID[relation.ToResourceID], view)
	}

	for i := range items {
		completeness := DeriveCompleteness(items[i], profiles[items[i].ID], relationsByResourceID[items[i].ID])
		items[i].Completeness = &completeness
	}
	return nil
}

func (s *ResourceService) GetProfile(id uint64) (*model.ResourceProfileResponse, error) {
	return s.GetProfileContext(context.Background(), id)
}

func (s *ResourceService) GetProfileContext(ctx context.Context, id uint64) (*model.ResourceProfileResponse, error) {
	if ctxRepo, ok := s.repo.(interface {
		GetResourceProfileContext(context.Context, uint64) (*model.ResourceProfileResponse, error)
	}); ok {
		return ctxRepo.GetResourceProfileContext(ctx, id)
	}
	if isRestrictedScopeContext(ctx) {
		if _, err := s.GetContext(ctx, id); err != nil {
			return nil, err
		}
	}
	profile, err := s.repo.GetResourceProfile(id)
	if err != nil {
		return nil, err
	}
	return profile, nil
}

func (s *ResourceService) GetEffectiveValues(ctx context.Context, id uint64) (map[string]model.EffectiveValue, error) {
	if _, err := s.GetContext(ctx, id); err != nil {
		return nil, err
	}
	repo, ok := s.repo.(effectiveValueRepository)
	if !ok {
		return nil, errors.New("effective value repository is required")
	}
	return repo.GetEffectiveValues(ctx, id)
}

func (s *ResourceService) SetManualOverride(ctx context.Context, actorUserID, id uint64, field string, value any, expectedVersion uint64) (uint64, error) {
	if actorUserID == 0 {
		return 0, errors.New("inventory audit actor is required")
	}
	repo, ok := s.repo.(effectiveValueRepository)
	if !ok {
		return 0, errors.New("effective value repository is required")
	}
	return repo.SetManualOverrideWithAudit(ctx, id, field, value, expectedVersion, actorUserID)
}

func (s *ResourceService) ClearManualOverride(ctx context.Context, actorUserID, id uint64, field string, expectedVersion uint64) error {
	if actorUserID == 0 {
		return errors.New("inventory audit actor is required")
	}
	repo, ok := s.repo.(effectiveValueRepository)
	if !ok {
		return errors.New("effective value repository is required")
	}
	return repo.ClearManualOverrideWithAudit(ctx, id, field, expectedVersion, actorUserID)
}

func (s *ResourceService) prepareCreate(ctx context.Context, input model.ResourceCreateInput) (model.ResourceCreateInput, error) {
	input = normalizeResourceCreateInput(input)
	if err := validateResourceCreateInput(input); err != nil {
		return model.ResourceCreateInput{}, err
	}
	if err := s.validateReferenceIDs(ctx, input.EnvironmentID, input.OwnerID); err != nil {
		return model.ResourceCreateInput{}, err
	}
	return input, nil
}

func (s *ResourceService) Create(ctx context.Context, input model.ResourceCreateInput) (*model.Resource, error) {
	prepared, err := s.prepareCreate(ctx, input)
	if err != nil {
		return nil, err
	}
	// A submitted profile object (even an empty one) is a profile write
	// request: route it through the atomic path so unsupported resource types
	// are rejected instead of silently dropping the profile.
	if prepared.Profile != nil {
		return s.repo.CreateResourceWithProfile(ctx, prepared, prepared.Profile)
	}
	return s.repo.CreateResource(ctx, prepared)
}

// CreateInventory validates an authenticated HTTP resource creation and writes
// the resource, optional profile, and inventory audit record in one transaction.
func (s *ResourceService) CreateInventory(ctx context.Context, actorUserID uint64, input model.ResourceCreateInput) (*model.Resource, error) {
	if actorUserID == 0 {
		return nil, errors.New("inventory audit actor is required")
	}
	prepared, err := s.prepareCreate(ctx, input)
	if err != nil {
		return nil, err
	}
	repo, ok := s.repo.(inventoryAuditResourceRepository)
	if !ok {
		return nil, errors.New("inventory audit repository is required")
	}
	return repo.CreateResourceWithAudit(ctx, prepared, prepared.Profile, actorUserID, "inventory.resource.created")
}

func (s *ResourceService) Update(ctx context.Context, id uint64, patch model.ResourcePatchRequest) (*model.Resource, error) {
	input, err := s.validateUpdate(ctx, id, patch)
	if err != nil {
		return nil, err
	}
	return s.repo.UpdateResource(ctx, id, input)
}

// UpdateInventory validates an authenticated HTTP mutation and requires the
// repository's fail-closed, same-transaction inventory audit path.
func (s *ResourceService) UpdateInventory(ctx context.Context, actorUserID, id uint64, patch model.ResourcePatchRequest) (*model.Resource, error) {
	if actorUserID == 0 {
		return nil, errors.New("inventory audit actor is required")
	}
	input, err := s.validateUpdate(ctx, id, patch)
	if err != nil {
		return nil, err
	}
	repo, ok := s.repo.(inventoryAuditResourceRepository)
	if !ok {
		return nil, errors.New("inventory audit repository is required")
	}
	return repo.UpdateResourceWithAudit(ctx, id, input, actorUserID, "inventory.resource.updated")
}

// ObserveHealth persists operational evidence without routing it through the
// inventory audit seam.
func (s *ResourceService) ObserveHealth(ctx context.Context, id uint64, observation model.HealthObservation) error {
	if id == 0 {
		return wrapValidation("resource id is required")
	}
	existing, err := s.Get(id)
	if err != nil {
		return err
	}
	if existing.IsArchived() {
		return ErrResourceArchived
	}
	if err := observation.Status.Validate(); err != nil {
		return wrapValidation("health status is not supported")
	}
	observation.Observer = strings.TrimSpace(observation.Observer)
	if observation.Observer == "" || len(observation.Observer) > 191 {
		return wrapValidation("observer must be between 1 and 191 characters")
	}
	if observation.ObservedAt.IsZero() {
		return wrapValidation("observedAt is required")
	}
	observedAt := observation.ObservedAt.UTC()
	if observedAt.Year() < 1000 || observedAt.After(time.Date(9999, 12, 31, 23, 59, 59, 999999000, time.UTC)) {
		return wrapValidation("observedAt must be within the UTC range 1000-01-01T00:00:00Z to 9999-12-31T23:59:59.999999Z")
	}
	repo, ok := s.repo.(healthObservationRepository)
	if !ok {
		return errors.New("health observation repository is required")
	}
	return repo.UpsertHealthObservation(ctx, id, observation)
}

func (s *ResourceService) validateUpdate(ctx context.Context, id uint64, patch model.ResourcePatchRequest) (model.ResourceUpdateInput, error) {
	if id == 0 {
		return model.ResourceUpdateInput{}, wrapValidation("resource id is required")
	}
	existing, err := s.Get(id)
	if err != nil {
		return model.ResourceUpdateInput{}, err
	}
	input, err := ValidateResourceUpdate(*existing, patch)
	if err != nil {
		return model.ResourceUpdateInput{}, err
	}
	if patch.EnvironmentID != nil || patch.OwnerID != nil {
		environmentID := existing.EnvironmentID
		ownerID := existing.OwnerID
		if patch.EnvironmentID != nil {
			environmentID = *patch.EnvironmentID
		}
		if patch.OwnerID != nil {
			ownerID = *patch.OwnerID
		}
		if err := s.validateReferenceIDs(ctx, environmentID, ownerID); err != nil {
			return model.ResourceUpdateInput{}, err
		}
	}
	return input, nil
}

func (s *ResourceService) validateArchive(id uint64, req model.ArchiveRequest) (*model.Resource, string, error) {
	if id == 0 {
		return nil, "", wrapValidation("resource id is required")
	}
	if req.Reason != nil {
		trimmed := strings.TrimSpace(*req.Reason)
		if trimmed == "" {
			return nil, "", wrapValidation("reason must be non-empty")
		}
		if len(trimmed) > model.MaxArchiveReasonLength {
			return nil, "", wrapValidation(fmt.Sprintf("reason must be at most %d characters", model.MaxArchiveReasonLength))
		}
	}
	existing, err := s.Get(id)
	if err != nil {
		return nil, "", err
	}
	reason := ""
	if req.Reason != nil {
		reason = *req.Reason
	}
	return existing, reason, nil
}

func (s *ResourceService) Archive(ctx context.Context, id uint64, req model.ArchiveRequest) (*model.Resource, error) {
	existing, reason, err := s.validateArchive(id, req)
	if err != nil {
		return nil, err
	}
	if existing.IsArchived() {
		return existing, nil
	}
	return s.repo.ArchiveResource(ctx, id, reason)
}

// ArchiveInventory archives a resource with actor attribution (archived_by) and
// a same-transaction inventory audit event.
func (s *ResourceService) ArchiveInventory(ctx context.Context, actorUserID, id uint64, req model.ArchiveRequest) (*model.Resource, error) {
	if actorUserID == 0 {
		return nil, errors.New("inventory audit actor is required")
	}
	existing, reason, err := s.validateArchive(id, req)
	if err != nil {
		return nil, err
	}
	if existing.IsArchived() {
		return existing, nil
	}
	repo, ok := s.repo.(inventoryAuditResourceRepository)
	if !ok {
		return nil, errors.New("inventory audit repository is required")
	}
	return repo.ArchiveResourceWithAudit(ctx, id, reason, actorUserID, "inventory.resource.archived")
}

func (s *ResourceService) Unarchive(ctx context.Context, id uint64) (*model.Resource, error) {
	if id == 0 {
		return nil, wrapValidation("resource id is required")
	}
	existing, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	if !existing.IsArchived() {
		return existing, nil
	}
	return s.repo.UnarchiveResource(ctx, id)
}

// UnarchiveInventory restores an archived resource and records a
// same-transaction inventory audit event.
func (s *ResourceService) UnarchiveInventory(ctx context.Context, actorUserID, id uint64) (*model.Resource, error) {
	if actorUserID == 0 {
		return nil, errors.New("inventory audit actor is required")
	}
	if id == 0 {
		return nil, wrapValidation("resource id is required")
	}
	existing, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	if !existing.IsArchived() {
		return existing, nil
	}
	repo, ok := s.repo.(inventoryAuditResourceRepository)
	if !ok {
		return nil, errors.New("inventory audit repository is required")
	}
	return repo.UnarchiveResourceWithAudit(ctx, id, actorUserID, "inventory.resource.unarchived")
}

func (s *ResourceService) validateReferenceIDs(ctx context.Context, environmentID, ownerID uint64) error {
	envExists, err := s.repo.EnvironmentExists(ctx, environmentID)
	if err != nil {
		return err
	}
	if !envExists {
		return ErrEnvironmentNotFound
	}
	ownerExists, err := s.repo.OwnerExists(ctx, ownerID)
	if err != nil {
		return err
	}
	if !ownerExists {
		return ErrOwnerNotFound
	}
	return nil
}
