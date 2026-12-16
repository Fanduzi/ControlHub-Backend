// Package api provides HTTP handlers and routing for the ControlHub REST API.
package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/testsupport/memoryuser"
)

type TestServer struct {
	Router       http.Handler
	deps         Dependencies
	resourceRepo *fakeResourceRepo
}

type fakeResourceRepo struct {
	resources             map[uint64]model.Resource
	listOrder             []uint64
	profiles              map[uint64]*model.ResourceProfileResponse
	effectiveValues       map[uint64]map[string]model.EffectiveValue
	nextID                uint64
	now                   time.Time
	previewCalls          int
	confirmCalls          int
	collectorConfirmCalls int
	collectorPrincipalID  uint64
	collectorMetadata     service.CollectorIngestionMetadata
	collectorConfirmErr   error
}

func (f *fakeResourceRepo) GetEffectiveValues(_ context.Context, resourceID uint64) (map[string]model.EffectiveValue, error) {
	values := make(map[string]model.EffectiveValue, len(f.effectiveValues[resourceID]))
	for field, value := range f.effectiveValues[resourceID] {
		values[field] = value
	}
	return values, nil
}

func (f *fakeResourceRepo) SetManualOverrideWithAudit(_ context.Context, resourceID uint64, field string, value any, expectedVersion, _ uint64) (uint64, error) {
	if _, err := f.GetResource(resourceID); err != nil {
		return 0, err
	}
	if f.effectiveValues[resourceID] == nil {
		f.effectiveValues[resourceID] = map[string]model.EffectiveValue{}
	}
	current := f.effectiveValues[resourceID][field].Provenance.Version
	if current != expectedVersion {
		return 0, service.ErrResourceConflict
	}
	next := current + 1
	f.effectiveValues[resourceID][field] = model.EffectiveValue{Value: value, Provenance: model.ValueProvenance{Kind: "manual_override", Version: next}}
	return next, nil
}

func (f *fakeResourceRepo) ClearManualOverrideWithAudit(_ context.Context, resourceID uint64, field string, expectedVersion, _ uint64) error {
	value, ok := f.effectiveValues[resourceID][field]
	if !ok {
		return service.ErrResourceNotFound
	}
	if value.Provenance.Version != expectedVersion {
		return service.ErrResourceConflict
	}
	delete(f.effectiveValues[resourceID], field)
	return nil
}

func (f *fakeResourceRepo) PreviewIngestion(_ context.Context, rows []service.IngestionRow) (*service.IngestionPreview, error) {
	preview := service.PreviewIngestion(rows, nil)
	return &preview, nil
}

func (f *fakeResourceRepo) ConfirmIngestion(_ context.Context, rows []service.IngestionRow, fingerprint string, _ uint64) (*service.IngestionPreview, error) {
	preview := service.PreviewIngestion(rows, nil)
	if len(rows) == 1 && rows[0].Name == "forced-conflict" {
		preview.Confirmable = false
		preview.Rows[0].Action = service.PreviewConflict
		preview.Rows[0].Conflict = "identity methods disagree"
		return &preview, service.ErrIngestionConflict
	}
	if preview.Fingerprint != fingerprint {
		return &preview, service.ErrIngestionFingerprintMismatch
	}
	return &preview, nil
}

func (f *fakeResourceRepo) ConfirmCollectorIngestion(ctx context.Context, principalID uint64, rows []service.IngestionRow, fingerprint string, metadata service.CollectorIngestionMetadata) (*service.IngestionPreview, error) {
	f.collectorConfirmCalls++
	f.collectorPrincipalID = principalID
	f.collectorMetadata = metadata
	if f.collectorConfirmErr != nil {
		return nil, f.collectorConfirmErr
	}
	return f.ConfirmIngestion(ctx, rows, fingerprint, 0)
}

func (f *fakeResourceRepo) GetResourceProfile(id uint64) (*model.ResourceProfileResponse, error) {
	res, err := f.GetResource(id)
	if err != nil {
		return nil, err
	}
	if p, ok := f.profiles[id]; ok {
		return cloneProfileResponse(p), nil
	}
	return &model.ResourceProfileResponse{
		ResourceID:      res.ID,
		ResourceType:    res.ResourceType,
		ResourceSubtype: res.ResourceSubtype,
		Profile:         map[string]any{},
	}, nil
}

func (f *fakeResourceRepo) GetResourceProfiles(_ context.Context, ids []uint64) (map[uint64]map[string]any, error) {
	profiles := make(map[uint64]map[string]any, len(ids))
	for _, id := range ids {
		profile, err := f.GetResourceProfile(id)
		if err != nil {
			return nil, err
		}
		profiles[id] = profile.Profile
	}
	return profiles, nil
}

func (f *fakeResourceRepo) UpsertHostProfile(_ context.Context, resourceID uint64, hostname, ipAddress, osName string) error {
	res := f.resources[resourceID]
	f.profiles[resourceID] = &model.ResourceProfileResponse{
		ResourceID:      res.ID,
		ResourceType:    model.ResourceTypeHost,
		ResourceSubtype: res.ResourceSubtype,
		Profile: map[string]any{
			"hostname":  hostname,
			"ipAddress": ipAddress,
			"osName":    osName,
		},
	}
	return nil
}

func (f *fakeResourceRepo) UpsertDatabaseInstanceProfile(_ context.Context, resourceID uint64, engine, version, host string, port int, role string) error {
	res := f.resources[resourceID]
	f.profiles[resourceID] = &model.ResourceProfileResponse{
		ResourceID:      res.ID,
		ResourceType:    model.ResourceTypeDatabaseInstance,
		ResourceSubtype: res.ResourceSubtype,
		Profile: map[string]any{
			"engine":  engine,
			"version": version,
			"host":    host,
			"port":    port,
			"role":    role,
		},
	}
	return nil
}

func (f *fakeResourceRepo) UpsertDatabaseClusterProfile(_ context.Context, resourceID uint64, engine, topologyMode, primaryEndpoint string) error {
	res := f.resources[resourceID]
	f.profiles[resourceID] = &model.ResourceProfileResponse{
		ResourceID:      res.ID,
		ResourceType:    model.ResourceTypeDatabaseCluster,
		ResourceSubtype: res.ResourceSubtype,
		Profile: map[string]any{
			"engine":          engine,
			"topologyMode":    topologyMode,
			"primaryEndpoint": primaryEndpoint,
		},
	}
	return nil
}

func (f *fakeResourceRepo) UpsertDomainNameProfile(_ context.Context, resourceID uint64, fqdn string) error {
	res := f.resources[resourceID]
	f.profiles[resourceID] = &model.ResourceProfileResponse{
		ResourceID:      res.ID,
		ResourceType:    model.ResourceTypeDomainName,
		ResourceSubtype: res.ResourceSubtype,
		Profile: map[string]any{
			"fqdn": fqdn,
		},
	}
	return nil
}

func (f *fakeResourceRepo) UpsertVirtualIPProfile(_ context.Context, resourceID uint64, ipAddress string) error {
	res := f.resources[resourceID]
	f.profiles[resourceID] = &model.ResourceProfileResponse{
		ResourceID:      res.ID,
		ResourceType:    model.ResourceTypeVirtualIP,
		ResourceSubtype: res.ResourceSubtype,
		Profile: map[string]any{
			"ipAddress": ipAddress,
		},
	}
	return nil
}

func (f *fakeResourceRepo) UpsertServiceProfile(_ context.Context, resourceID uint64, systemName, repositoryUrl, runtimeEnv string) error {
	res := f.resources[resourceID]
	f.profiles[resourceID] = &model.ResourceProfileResponse{
		ResourceID:      res.ID,
		ResourceType:    model.ResourceTypeService,
		ResourceSubtype: res.ResourceSubtype,
		Profile: map[string]any{
			"systemName":    systemName,
			"repositoryUrl": repositoryUrl,
			"runtimeEnv":    runtimeEnv,
		},
	}
	return nil
}

func (f *fakeResourceRepo) UpsertDatabaseProxyProfile(_ context.Context, resourceID uint64, technologySubtype, host string, port int, role, version string) error {
	res := f.resources[resourceID]
	f.profiles[resourceID] = &model.ResourceProfileResponse{
		ResourceID:      res.ID,
		ResourceType:    model.ResourceTypeDatabaseProxy,
		ResourceSubtype: res.ResourceSubtype,
		Profile: map[string]any{
			"technologySubtype": technologySubtype,
			"host":              host,
			"port":              port,
			"role":              role,
			"version":           version,
		},
	}
	return nil
}

func (f *fakeResourceRepo) UpsertControlPlaneComponentProfile(_ context.Context, resourceID uint64, componentSubtype, endpoint, version, role string) error {
	res := f.resources[resourceID]
	f.profiles[resourceID] = &model.ResourceProfileResponse{
		ResourceID:      res.ID,
		ResourceType:    model.ResourceTypeControlPlaneComponent,
		ResourceSubtype: res.ResourceSubtype,
		Profile: map[string]any{
			"componentSubtype": componentSubtype,
			"endpoint":         endpoint,
			"version":          version,
			"role":             role,
		},
	}
	return nil
}

func (f *fakeResourceRepo) DeleteProfile(_ context.Context, resourceID uint64, _ string) error {
	delete(f.profiles, resourceID)
	return nil
}

func (f *fakeResourceRepo) PutProfileWithAudit(ctx context.Context, resourceID uint64, resourceType model.ResourceType, fields map[string]any, _ uint64, _ string) error {
	switch resourceType {
	case model.ResourceTypeHost:
		return f.UpsertHostProfile(ctx, resourceID, profileString(fields, "hostname"), profileString(fields, "ipAddress"), profileString(fields, "osName"))
	case model.ResourceTypeDatabaseInstance:
		return f.UpsertDatabaseInstanceProfile(ctx, resourceID, profileString(fields, "engine"), profileString(fields, "version"), profileString(fields, "host"), profileInt(fields, "port"), profileString(fields, "role"))
	case model.ResourceTypeDatabaseCluster:
		return f.UpsertDatabaseClusterProfile(ctx, resourceID, profileString(fields, "engine"), profileString(fields, "topologyMode"), profileString(fields, "primaryEndpoint"))
	case model.ResourceTypeService:
		return f.UpsertServiceProfile(ctx, resourceID, profileString(fields, "systemName"), profileString(fields, "repositoryUrl"), profileString(fields, "runtimeEnv"))
	case model.ResourceTypeDomainName:
		return f.UpsertDomainNameProfile(ctx, resourceID, profileString(fields, "fqdn"))
	case model.ResourceTypeVirtualIP:
		return f.UpsertVirtualIPProfile(ctx, resourceID, profileString(fields, "ipAddress"))
	case model.ResourceTypeDatabaseProxy:
		return f.UpsertDatabaseProxyProfile(ctx, resourceID, profileString(fields, "technologySubtype"), profileString(fields, "host"), profileInt(fields, "port"), profileString(fields, "role"), profileString(fields, "version"))
	case model.ResourceTypeControlPlaneComponent:
		return f.UpsertControlPlaneComponentProfile(ctx, resourceID, profileString(fields, "componentSubtype"), profileString(fields, "endpoint"), profileString(fields, "version"), profileString(fields, "role"))
	default:
		return service.ErrProfileNotSupported
	}
}

func (f *fakeResourceRepo) PatchProfileWithAudit(ctx context.Context, resourceID uint64, resourceType model.ResourceType, fields map[string]any, _ uint64, _ string) error {
	return f.PatchProfile(ctx, resourceID, resourceType, fields)
}

func (f *fakeResourceRepo) DeleteProfileWithAudit(ctx context.Context, resourceID uint64, resourceType model.ResourceType, _ uint64, _ string) error {
	return f.DeleteProfile(ctx, resourceID, string(resourceType))
}

// PatchProfile mirrors the real repository's atomic partial merge: submitted
// fields are applied on top of the current profile, omitted fields are kept,
// and the row is created when absent.
func (f *fakeResourceRepo) PatchProfile(ctx context.Context, resourceID uint64, resourceType model.ResourceType, fields map[string]any) error {
	current, ok := f.profiles[resourceID]
	if !ok {
		current = &model.ResourceProfileResponse{ResourceID: resourceID, ResourceType: resourceType, Profile: map[string]any{}}
	}
	merged := cloneProfileResponse(current)
	for key, value := range fields {
		merged.Profile[key] = value
	}

	switch resourceType {
	case model.ResourceTypeHost:
		return f.UpsertHostProfile(ctx, resourceID, profileString(merged.Profile, "hostname"), profileString(merged.Profile, "ipAddress"), profileString(merged.Profile, "osName"))
	case model.ResourceTypeDatabaseInstance:
		return f.UpsertDatabaseInstanceProfile(ctx, resourceID, profileString(merged.Profile, "engine"), profileString(merged.Profile, "version"), profileString(merged.Profile, "host"), profileInt(merged.Profile, "port"), profileString(merged.Profile, "role"))
	case model.ResourceTypeDatabaseCluster:
		return f.UpsertDatabaseClusterProfile(ctx, resourceID, profileString(merged.Profile, "engine"), profileString(merged.Profile, "topologyMode"), profileString(merged.Profile, "primaryEndpoint"))
	case model.ResourceTypeService:
		return f.UpsertServiceProfile(ctx, resourceID, profileString(merged.Profile, "systemName"), profileString(merged.Profile, "repositoryUrl"), profileString(merged.Profile, "runtimeEnv"))
	case model.ResourceTypeDomainName:
		return f.UpsertDomainNameProfile(ctx, resourceID, profileString(merged.Profile, "fqdn"))
	case model.ResourceTypeVirtualIP:
		return f.UpsertVirtualIPProfile(ctx, resourceID, profileString(merged.Profile, "ipAddress"))
	case model.ResourceTypeDatabaseProxy:
		return f.UpsertDatabaseProxyProfile(ctx, resourceID, profileString(merged.Profile, "technologySubtype"), profileString(merged.Profile, "host"), profileInt(merged.Profile, "port"), profileString(merged.Profile, "role"), profileString(merged.Profile, "version"))
	case model.ResourceTypeControlPlaneComponent:
		return f.UpsertControlPlaneComponentProfile(ctx, resourceID, profileString(merged.Profile, "componentSubtype"), profileString(merged.Profile, "endpoint"), profileString(merged.Profile, "version"), profileString(merged.Profile, "role"))
	default:
		return service.ErrProfileNotSupported
	}
}

func (f *fakeResourceRepo) ListResources(_ context.Context, q model.ResourceListQuery) ([]model.Resource, int, error) {
	filtered := make([]model.Resource, 0, len(f.listOrder))
	for _, id := range f.listOrder {
		item, ok := f.resources[id]
		if !ok {
			continue
		}
		if len(q.IDs) > 0 && !containsUint64(q.IDs, item.ID) {
			continue
		}
		if len(q.ResourceTypes) > 0 && !containsString(q.ResourceTypes, string(item.ResourceType)) {
			continue
		}
		if len(q.EnvironmentIDs) > 0 && !containsUint64(q.EnvironmentIDs, item.EnvironmentID) {
			continue
		}
		if len(q.LifecycleStatus) > 0 && !containsString(q.LifecycleStatus, item.LifecycleStatus) {
			continue
		}
		if len(q.HealthStatuses) > 0 && !containsString(q.HealthStatuses, item.HealthStatus) {
			continue
		}
		if len(q.ResourceSubtypes) > 0 && !containsString(q.ResourceSubtypes, item.ResourceSubtype) {
			continue
		}
		if q.Query != "" {
			lq := strings.ToLower(q.Query)
			labelMatch := false
			for _, v := range item.Labels {
				if strings.Contains(strings.ToLower(v), lq) {
					labelMatch = true
					break
				}
			}
			if !strings.Contains(strings.ToLower(item.Name), lq) &&
				!strings.Contains(strings.ToLower(item.DisplayName), lq) &&
				!strings.Contains(strings.ToLower(item.ExternalID), lq) &&
				!labelMatch {
				continue
			}
		}
		if q.ArchivedOnly && !item.IsArchived() {
			continue
		}
		if !q.ArchivedOnly && !q.IncludeArchived && item.IsArchived() {
			continue
		}
		filtered = append(filtered, cloneResource(item))
	}

	total := len(filtered)
	offset := (q.Page - 1) * q.PageSize
	if offset >= total {
		return []model.Resource{}, total, nil
	}
	end := offset + q.PageSize
	if end > total {
		end = total
	}
	return filtered[offset:end], total, nil
}

func (f *fakeResourceRepo) GetResource(id uint64) (*model.Resource, error) {
	res, ok := f.resources[id]
	if !ok {
		return nil, service.ErrResourceNotFound
	}
	cloned := cloneResource(res)
	if profile, ok := f.profiles[id]; ok {
		cloned.ProfileSummary = profileToSummary(cloned.ResourceType, profile.Profile)
	}
	return &cloned, nil
}

func (f *fakeResourceRepo) CreateResource(_ context.Context, input model.ResourceCreateInput) (*model.Resource, error) {
	for _, existing := range f.resources {
		if existing.EnvironmentID == input.EnvironmentID && existing.ResourceType == input.ResourceType && existing.Name == input.Name {
			return nil, service.ErrResourceNameConflict
		}
		for _, alias := range existing.Aliases {
			if existing.EnvironmentID == input.EnvironmentID && containsString(input.Aliases, alias) {
				return nil, service.ErrResourceAliasConflict
			}
		}
		for _, current := range existing.ExternalIdentifiers {
			for _, next := range input.ExternalIdentifiers {
				if current == next {
					return nil, service.ErrResourceExternalIdentifierConflict
				}
			}
		}
	}

	f.nextID++
	createdAt := f.now.Add(time.Duration(f.nextID) * time.Minute)
	created := model.Resource{
		ID:                  10000 + f.nextID,
		ResourceType:        input.ResourceType,
		ResourceSubtype:     input.ResourceSubtype,
		Name:                input.Name,
		DisplayName:         input.DisplayName,
		EnvironmentID:       input.EnvironmentID,
		OwnerID:             input.OwnerID,
		LifecycleStatus:     string(input.LifecycleStatus),
		HealthStatus:        string(input.HealthStatus),
		Origin:              input.Origin,
		Aliases:             append([]string(nil), input.Aliases...),
		ExternalIdentifiers: append([]model.ResourceExternalIdentifier(nil), input.ExternalIdentifiers...),
		Source:              input.Source,
		ExternalID:          input.ExternalID,
		Labels:              cloneLabels(input.Labels),
		CreatedAt:           createdAt,
		UpdatedAt:           createdAt,
	}
	f.resources[created.ID] = created
	f.listOrder = append(f.listOrder, created.ID)

	cloned := cloneResource(created)
	return &cloned, nil
}

// CreateResourceWithProfile mirrors the real repository's create-with-profile
// seam: the resource is created first and the typed profile is written on top;
// resource types without a profile table are rejected, matching
// service.ErrProfileNotSupported semantics for the create path.
func (f *fakeResourceRepo) CreateResourceWithProfile(ctx context.Context, input model.ResourceCreateInput, profile map[string]any) (*model.Resource, error) {
	var (
		created *model.Resource
		err     error
	)
	switch input.ResourceType {
	case model.ResourceTypeHost:
		created, err = f.CreateResource(ctx, input)
		if err == nil {
			err = f.UpsertHostProfile(ctx, created.ID, profileString(profile, "hostname"), profileString(profile, "ipAddress"), profileString(profile, "osName"))
		}
	case model.ResourceTypeDatabaseInstance:
		created, err = f.CreateResource(ctx, input)
		if err == nil {
			err = f.UpsertDatabaseInstanceProfile(ctx, created.ID, profileString(profile, "engine"), profileString(profile, "version"), profileString(profile, "host"), profileInt(profile, "port"), profileString(profile, "role"))
		}
	case model.ResourceTypeDatabaseCluster:
		created, err = f.CreateResource(ctx, input)
		if err == nil {
			err = f.UpsertDatabaseClusterProfile(ctx, created.ID, profileString(profile, "engine"), profileString(profile, "topologyMode"), profileString(profile, "primaryEndpoint"))
		}
	case model.ResourceTypeService:
		created, err = f.CreateResource(ctx, input)
		if err == nil {
			err = f.UpsertServiceProfile(ctx, created.ID, profileString(profile, "systemName"), profileString(profile, "repositoryUrl"), profileString(profile, "runtimeEnv"))
		}
	case model.ResourceTypeDomainName:
		created, err = f.CreateResource(ctx, input)
		if err == nil {
			err = f.UpsertDomainNameProfile(ctx, created.ID, profileString(profile, "fqdn"))
		}
	case model.ResourceTypeDatabaseProxy:
		created, err = f.CreateResource(ctx, input)
		if err == nil {
			err = f.UpsertDatabaseProxyProfile(ctx, created.ID, profileString(profile, "technologySubtype"), profileString(profile, "host"), profileInt(profile, "port"), profileString(profile, "role"), profileString(profile, "version"))
		}
	case model.ResourceTypeVirtualIP:
		created, err = f.CreateResource(ctx, input)
		if err == nil {
			err = f.UpsertVirtualIPProfile(ctx, created.ID, profileString(profile, "ipAddress"))
		}
	case model.ResourceTypeControlPlaneComponent:
		created, err = f.CreateResource(ctx, input)
		if err == nil {
			err = f.UpsertControlPlaneComponentProfile(ctx, created.ID, profileString(profile, "componentSubtype"), profileString(profile, "endpoint"), profileString(profile, "version"), profileString(profile, "role"))
		}
	default:
		return nil, service.ErrProfileNotSupported
	}
	if err != nil {
		return nil, err
	}
	return created, nil
}

func profileString(profile map[string]any, key string) string {
	v, ok := profile[key]
	if !ok {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return fmt.Sprintf("%v", v)
	}
	return s
}

func profileInt(profile map[string]any, key string) int {
	v, ok := profile[key]
	if !ok {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	default:
		return 0
	}
}

func (f *fakeResourceRepo) UpdateResource(_ context.Context, id uint64, input model.ResourceUpdateInput) (*model.Resource, error) {
	existing, ok := f.resources[id]
	if !ok {
		return nil, service.ErrResourceNotFound
	}

	updated := cloneResource(existing)
	if input.Name != nil {
		updated.Name = *input.Name
	}
	if input.ResourceSubtype != nil {
		updated.ResourceSubtype = *input.ResourceSubtype
	}
	if input.DisplayName != nil {
		updated.DisplayName = *input.DisplayName
	}
	if input.EnvironmentID != nil {
		updated.EnvironmentID = *input.EnvironmentID
	}
	if input.OwnerID != nil {
		updated.OwnerID = *input.OwnerID
	}
	if input.LifecycleStatus != nil {
		updated.LifecycleStatus = string(*input.LifecycleStatus)
	}
	if input.HealthStatus != nil {
		updated.HealthStatus = string(*input.HealthStatus)
		override := *input.HealthStatus
		updated.ManualHealthOverride = &override
	}
	if input.ClearHealthStatus {
		updated.ManualHealthOverride = nil
	}
	if input.Aliases != nil {
		updated.Aliases = append([]string(nil), (*input.Aliases)...)
	}
	if input.ExternalIdentifiers != nil {
		updated.ExternalIdentifiers = append([]model.ResourceExternalIdentifier(nil), (*input.ExternalIdentifiers)...)
	}
	if input.ExternalID != nil {
		updated.ExternalID = *input.ExternalID
	}
	if input.Labels != nil {
		updated.Labels = cloneLabels(*input.Labels)
	}
	updated.UpdatedAt = existing.UpdatedAt.Add(time.Minute)

	f.resources[id] = updated
	cloned := cloneResource(updated)
	return &cloned, nil
}

func (f *fakeResourceRepo) UpdateResourceWithAudit(ctx context.Context, id uint64, input model.ResourceUpdateInput, _ uint64, _ string) (*model.Resource, error) {
	return f.UpdateResource(ctx, id, input)
}

func (f *fakeResourceRepo) UpsertHealthObservation(_ context.Context, resourceID uint64, observation model.HealthObservation) error {
	resource, ok := f.resources[resourceID]
	if !ok {
		return service.ErrResourceNotFound
	}
	observedAt := observation.ObservedAt
	resource.HealthStatus = string(observation.Status)
	resource.HealthFreshness = model.HealthFreshnessFresh
	resource.HealthObservedAt = &observedAt
	resource.HealthObserver = observation.Observer
	f.resources[resourceID] = resource
	return nil
}

func (f *fakeResourceRepo) PreviewBulkResourceMutation(_ context.Context, request service.BulkResourceMutationRequest) (service.BulkResourcePreview, error) {
	f.previewCalls++
	if err := service.ValidateBulkResourceMutation(request); err != nil {
		return service.BulkResourcePreview{}, fmt.Errorf("%w: %v", service.ErrValidationFailed, err)
	}
	snapshots := make([]service.ResourceMutationSnapshot, 0, len(request.Targets))
	for _, target := range request.Targets {
		if resource, ok := f.resources[target.ResourceID]; ok {
			snapshots = append(snapshots, fakeBulkResourceSnapshot(resource))
		}
	}
	return service.PreviewBulkResourceMutation(request, snapshots)
}

func (f *fakeResourceRepo) ConfirmBulkResourceMutation(ctx context.Context, request service.BulkResourceMutationRequest, fingerprint string, _ uint64) (service.BulkResourcePreview, error) {
	f.confirmCalls++
	preview, err := f.PreviewBulkResourceMutation(ctx, request)
	if err != nil {
		return preview, err
	}
	if !preview.Confirmable || preview.Fingerprint != fingerprint {
		return preview, service.ErrBulkResourceMutationConflict
	}
	for _, target := range request.Targets {
		resource := f.resources[target.ResourceID]
		labels := cloneLabels(resource.Labels)
		for key, value := range request.Labels.Add {
			labels[key] = value
		}
		for key, value := range request.Labels.Update {
			labels[key] = value
		}
		for _, key := range request.Labels.Remove {
			delete(labels, key)
		}
		resource.Labels = labels
		resource.UpdatedAt = resource.UpdatedAt.Add(time.Minute)
		f.resources[target.ResourceID] = resource
	}
	return preview, nil
}

func fakeBulkResourceSnapshot(resource model.Resource) service.ResourceMutationSnapshot {
	return service.ResourceMutationSnapshot{ID: resource.ID, Version: resource.UpdatedAt.UTC().Format(time.RFC3339Nano), Fields: map[string]any{"name": resource.Name, "resourceSubtype": resource.ResourceSubtype, "displayName": resource.DisplayName, "environmentId": resource.EnvironmentID, "ownerId": resource.OwnerID, "lifecycleStatus": resource.LifecycleStatus, "healthStatus": resource.HealthStatus, "externalId": resource.ExternalID}, Labels: cloneLabels(resource.Labels)}
}

func (f *fakeResourceRepo) EnvironmentExists(_ context.Context, id uint64) (bool, error) {
	return id >= 1 && id <= 3, nil
}

func (f *fakeResourceRepo) OwnerExists(_ context.Context, id uint64) (bool, error) {
	return id >= 1 && id <= 5, nil
}

func (f *fakeResourceRepo) CreateResourceWithAudit(ctx context.Context, input model.ResourceCreateInput, profile map[string]any, _ uint64, _ string) (*model.Resource, error) {
	if profile != nil {
		return f.CreateResourceWithProfile(ctx, input, profile)
	}
	return f.CreateResource(ctx, input)
}

func (f *fakeResourceRepo) ArchiveResource(_ context.Context, id uint64, reason string) (*model.Resource, error) {
	res, ok := f.resources[id]
	if !ok {
		return nil, service.ErrResourceNotFound
	}
	now := f.now.Add(time.Duration(f.nextID+100) * time.Minute)
	res.ArchivedAt = &now
	res.ArchiveReason = &reason
	f.resources[id] = res
	cloned := cloneResource(res)
	return &cloned, nil
}

func (f *fakeResourceRepo) ArchiveResourceWithAudit(ctx context.Context, id uint64, reason string, actorUserID uint64, _ string) (*model.Resource, error) {
	archived, err := f.ArchiveResource(ctx, id, reason)
	if err != nil {
		return nil, err
	}
	res := f.resources[id]
	res.ArchivedBy = &actorUserID
	f.resources[id] = res
	archived.ArchivedBy = &actorUserID
	return archived, nil
}

func (f *fakeResourceRepo) UnarchiveResource(_ context.Context, id uint64) (*model.Resource, error) {
	res, ok := f.resources[id]
	if !ok {
		return nil, service.ErrResourceNotFound
	}
	res.ArchivedAt = nil
	res.ArchivedBy = nil
	res.ArchiveReason = nil
	f.resources[id] = res
	cloned := cloneResource(res)
	return &cloned, nil
}

func (f *fakeResourceRepo) UnarchiveResourceWithAudit(ctx context.Context, id uint64, _ uint64, _ string) (*model.Resource, error) {
	return f.UnarchiveResource(ctx, id)
}

type fakeRelationRepo struct {
	resources *fakeResourceRepo
	relations map[uint64]model.ResourceRelation
	order     []uint64
	nextID    uint64
	now       time.Time
}

func (f *fakeRelationRepo) ListByResourceID(resourceID uint64) ([]model.ResourceRelation, error) {
	items := make([]model.ResourceRelation, 0)
	for _, id := range f.order {
		relation, ok := f.relations[id]
		if !ok {
			continue
		}
		if relation.FromResourceID == resourceID || relation.ToResourceID == resourceID {
			items = append(items, relation)
		}
	}
	return items, nil
}

func (f *fakeRelationRepo) ListRelationsByResourceIDs(ids []uint64) ([]model.ResourceRelation, error) {
	idSet := make(map[uint64]bool, len(ids))
	for _, id := range ids {
		idSet[id] = true
	}
	items := make([]model.ResourceRelation, 0)
	for _, id := range f.order {
		relation, ok := f.relations[id]
		if ok && (idSet[relation.FromResourceID] || idSet[relation.ToResourceID]) {
			items = append(items, relation)
		}
	}
	return items, nil
}

func (f *fakeRelationRepo) ListRelationViewsByResourceID(resourceID uint64) ([]model.ResourceRelationView, error) {
	items := make([]model.ResourceRelationView, 0)
	for _, id := range f.order {
		relation, ok := f.relations[id]
		if !ok {
			continue
		}
		if relation.FromResourceID != resourceID && relation.ToResourceID != resourceID {
			continue
		}
		var relatedID uint64
		if relation.FromResourceID == resourceID {
			relatedID = relation.ToResourceID
		} else {
			relatedID = relation.FromResourceID
		}
		related, err := f.resources.GetResource(relatedID)
		if err != nil {
			continue
		}
		direction := "outgoing"
		if relation.ToResourceID == resourceID {
			direction = "incoming"
		}
		items = append(items, model.ResourceRelationView{
			ID:                           relation.ID,
			FromResourceID:               relation.FromResourceID,
			ToResourceID:                 relation.ToResourceID,
			RelationType:                 relation.RelationType,
			Direction:                    direction,
			CreatedAt:                    relation.CreatedAt,
			RelatedResourceID:            related.ID,
			RelatedResourceName:          related.Name,
			RelatedResourceDisplayName:   related.DisplayName,
			RelatedResourceType:          string(related.ResourceType),
			RelatedResourceSubtype:       related.ResourceSubtype,
			RelatedResourceHealthStatus:  related.HealthStatus,
			RelatedResourceLifecycleStat: related.LifecycleStatus,
		})
	}
	return items, nil
}

func (f *fakeRelationRepo) ListClusterMembers(clusterID uint64) ([]model.ClusterMemberView, error) {
	items := make([]model.ClusterMemberView, 0)
	for _, id := range f.order {
		relation, ok := f.relations[id]
		if !ok {
			continue
		}
		if relation.ToResourceID != clusterID || relation.RelationType != model.RelationTypeMemberOf {
			continue
		}
		member, err := f.resources.GetResource(relation.FromResourceID)
		if err != nil {
			continue
		}
		var summary *model.ProfileSummary
		if profile, ok := f.resources.profiles[member.ID]; ok {
			summary = profileToSummary(member.ResourceType, profile.Profile)
		}
		items = append(items, model.ClusterMemberView{
			ResourceID:      member.ID,
			Name:            member.Name,
			DisplayName:     member.DisplayName,
			ResourceType:    string(member.ResourceType),
			ResourceSubtype: member.ResourceSubtype,
			LifecycleStatus: member.LifecycleStatus,
			HealthStatus:    member.HealthStatus,
			ProfileSummary:  summary,
		})
	}
	return items, nil
}

func profileToSummary(resourceType model.ResourceType, profile map[string]any) *model.ProfileSummary {
	switch resourceType {
	case model.ResourceTypeDatabaseInstance:
		s := &model.ProfileSummary{}
		if v, ok := profile["hostname"]; !ok {
			if v, ok := profile["host"]; ok {
				s.Hostname = fmt.Sprintf("%v", v)
			}
		} else {
			s.Hostname = fmt.Sprintf("%v", v)
		}
		if v, ok := profile["port"]; ok {
			switch p := v.(type) {
			case float64:
				s.Port = int(p)
			case int:
				s.Port = p
			}
		}
		if v, ok := profile["engine"]; ok {
			s.Engine = fmt.Sprintf("%v", v)
		}
		if v, ok := profile["version"]; ok {
			s.Version = fmt.Sprintf("%v", v)
		}
		if v, ok := profile["role"]; ok {
			s.Role = fmt.Sprintf("%v", v)
		}
		return s
	case model.ResourceTypeDatabaseProxy:
		s := &model.ProfileSummary{}
		if v, ok := profile["host"]; ok {
			s.Hostname = fmt.Sprintf("%v", v)
		}
		if v, ok := profile["port"]; ok {
			switch p := v.(type) {
			case float64:
				s.Port = int(p)
			case int:
				s.Port = p
			}
		}
		if v, ok := profile["role"]; ok {
			s.Role = fmt.Sprintf("%v", v)
		}
		if v, ok := profile["version"]; ok {
			s.Version = fmt.Sprintf("%v", v)
		}
		return s
	case model.ResourceTypeHost:
		s := &model.ProfileSummary{}
		if v, ok := profile["hostname"]; ok {
			s.Hostname = fmt.Sprintf("%v", v)
		}
		if v, ok := profile["ipAddress"]; ok {
			s.IP = fmt.Sprintf("%v", v)
		}
		return s
	default:
		return nil
	}
}

func (f *fakeRelationRepo) GetResource(id uint64) (*model.Resource, error) {
	return f.resources.GetResource(id)
}

func (f *fakeRelationRepo) CreateRelation(_ context.Context, input model.RelationCreateInput) (*model.ResourceRelation, error) {
	for _, existing := range f.relations {
		if existing.FromResourceID == input.FromResourceID && existing.ToResourceID == input.ToResourceID && existing.RelationType == input.RelationType {
			return nil, service.ErrRelationConflict
		}
	}

	f.nextID++
	relation := model.ResourceRelation{
		ID:             20000 + f.nextID,
		FromResourceID: input.FromResourceID,
		ToResourceID:   input.ToResourceID,
		RelationType:   input.RelationType,
		CreatedAt:      f.now.Add(time.Duration(f.nextID) * time.Minute),
	}
	f.relations[relation.ID] = relation
	f.order = append(f.order, relation.ID)

	return &relation, nil
}

func (f *fakeRelationRepo) CreateRelationWithAudit(ctx context.Context, input model.RelationCreateInput, _ uint64, _ string) (*model.ResourceRelation, error) {
	return f.CreateRelation(ctx, input)
}

func (f *fakeRelationRepo) DeleteRelation(_ context.Context, relationID uint64) error {
	if _, ok := f.relations[relationID]; !ok {
		return service.ErrRelationNotFound
	}
	delete(f.relations, relationID)
	filtered := make([]uint64, 0, len(f.order))
	for _, id := range f.order {
		if id != relationID {
			filtered = append(filtered, id)
		}
	}
	f.order = filtered
	return nil
}

func (f *fakeRelationRepo) DeleteRelationWithAudit(ctx context.Context, relationID, _ uint64, _ string) error {
	return f.DeleteRelation(ctx, relationID)
}

type fakeTopologyRepo struct {
	resources *fakeResourceRepo
	relations *fakeRelationRepo
}

func (f *fakeTopologyRepo) GetResourceContext(_ context.Context, id uint64) (*model.Resource, error) {
	return f.resources.GetResource(id)
}

func (f *fakeTopologyRepo) GetResourcesByIDsContext(ctx context.Context, ids []uint64) (map[uint64]*model.Resource, error) {
	out := make(map[uint64]*model.Resource, len(ids))
	for _, id := range ids {
		res, err := f.GetResourceContext(ctx, id)
		if err != nil {
			continue
		}
		out[id] = res
	}
	return out, nil
}

func (f *fakeTopologyRepo) ListRelationsByResourceIDs(ids []uint64) ([]model.ResourceRelation, error) {
	idSet := make(map[uint64]bool, len(ids))
	for _, id := range ids {
		idSet[id] = true
	}
	var result []model.ResourceRelation
	for _, id := range f.relations.order {
		rel, ok := f.relations.relations[id]
		if !ok {
			continue
		}
		if idSet[rel.FromResourceID] || idSet[rel.ToResourceID] {
			result = append(result, rel)
		}
	}
	return result, nil
}

func (f *fakeTopologyRepo) ListTopologyRelationsByResourceIDs(_ context.Context, ids []uint64, direction model.TopologyDirection, relationType model.RelationType, limit int) ([]model.ResourceRelation, error) {
	items, err := f.ListRelationsByResourceIDs(ids)
	if err != nil {
		return nil, err
	}
	filtered := items[:0]
	for _, item := range items {
		if relationType != "" && item.RelationType != relationType {
			continue
		}
		if direction == model.TopologyDirectionUpstream && !containsUint64(ids, item.ToResourceID) {
			continue
		}
		if direction == model.TopologyDirectionDownstream && !containsUint64(ids, item.FromResourceID) {
			continue
		}
		filtered = append(filtered, item)
	}
	items = filtered
	if len(items) > limit {
		items = items[:limit]
	}
	return items, nil
}

func (f *fakeTopologyRepo) ListTopologyCandidates(_ context.Context, environmentID uint64, limit int) ([]model.Resource, error) {
	result := make([]model.Resource, 0)
	for _, resource := range f.resources.resources {
		if resource.EnvironmentID != environmentID {
			continue
		}
		if resource.ResourceType != model.ResourceTypeService &&
			resource.ResourceType != model.ResourceTypeDatabaseCluster &&
			resource.ResourceType != model.ResourceTypeDatabaseProxy &&
			resource.HealthStatus != string(model.HealthStatusWarning) &&
			resource.HealthStatus != string(model.HealthStatusCritical) {
			continue
		}
		result = append(result, resource)
	}
	sort.Slice(result, func(i, j int) bool {
		iTyped := result[i].ResourceType == model.ResourceTypeService || result[i].ResourceType == model.ResourceTypeDatabaseCluster || result[i].ResourceType == model.ResourceTypeDatabaseProxy
		jTyped := result[j].ResourceType == model.ResourceTypeService || result[j].ResourceType == model.ResourceTypeDatabaseCluster || result[j].ResourceType == model.ResourceTypeDatabaseProxy
		if iTyped != jTyped {
			return iTyped
		}
		if result[i].Name != result[j].Name {
			return result[i].Name < result[j].Name
		}
		return result[i].ID < result[j].ID
	})
	if len(result) > limit {
		result = result[:limit]
	}
	return result, nil
}

type fakeAuditRepo struct{}

func (fakeAuditRepo) ListAuditEvents(_ context.Context, q model.AuditListQuery) ([]model.AuditEvent, int, error) {
	targetResourceID := uint64(1)
	targetEnvironmentID := uint64(1)
	actor1 := uint64(1)
	actor2 := uint64(2)
	all := []model.AuditEvent{
		{ID: 1, ActorUserID: &actor1, Actor: &model.QueryExecutionActor{Kind: model.QueryExecutionActorUser, DisplayName: "ControlHub Admin"}, TargetResourceID: &targetResourceID, EventType: "resource.updated", Result: "success", Changes: []model.AuditChange{{Field: "ownerId", Operation: model.AuditChangeUpdate, Before: float64(1), After: float64(2)}}, CreatedAt: time.Date(2026, 4, 11, 21, 0, 0, 0, time.UTC)},
		{ID: 2, ActorUserID: &actor2, Actor: &model.QueryExecutionActor{Kind: model.QueryExecutionActorUser, DisplayName: "ControlHub Editor"}, TargetResourceID: nil, EventType: "resource.created", Result: "failure", CreatedAt: time.Date(2026, 4, 11, 22, 0, 0, 0, time.UTC)},
	}

	filtered := make([]model.AuditEvent, 0)
	for _, item := range all {
		if q.TargetResourceID != nil {
			if item.TargetResourceID == nil || *item.TargetResourceID != *q.TargetResourceID {
				continue
			}
		}
		if q.EnvironmentID != nil && (item.TargetResourceID == nil || *q.EnvironmentID != targetEnvironmentID) {
			continue
		}
		if len(q.EventTypes) > 0 && !containsString(q.EventTypes, item.EventType) {
			continue
		}
		if len(q.Results) > 0 && !containsString(q.Results, item.Result) {
			continue
		}
		filtered = append(filtered, item)
	}

	total := len(filtered)
	offset := (q.Page - 1) * q.PageSize
	if offset >= total {
		return []model.AuditEvent{}, total, nil
	}
	end := offset + q.PageSize
	if end > total {
		end = total
	}
	return filtered[offset:end], total, nil
}

func (fakeAuditRepo) ListByResourceID(resourceID uint64) ([]model.AuditEvent, error) {
	actor := uint64(1)
	return []model.AuditEvent{{ID: 1, ActorUserID: &actor, Actor: &model.QueryExecutionActor{Kind: model.QueryExecutionActorUser, DisplayName: "ControlHub Admin"}, TargetResourceID: &resourceID, EventType: "resource.updated", Result: "success", Changes: []model.AuditChange{{Field: "ownerId", Operation: model.AuditChangeUpdate, Before: float64(1), After: float64(2)}}, CreatedAt: time.Date(2026, 4, 11, 21, 0, 0, 0, time.UTC)}}, nil
}

// fakeQueryTargetRow pairs a raw query target with the environment id used for
// server-side filtering in the fake.
type fakeQueryTargetRow struct {
	target        model.QueryTarget
	environmentID uint64
}

// fakeQueryTargetRepo returns curated raw query targets (identity + connection
// context only). The service derives capability/readiness/governance from
// these, so the fake exercises the full derivation path through the handler.
type fakeQueryTargetRepo struct {
	targets []fakeQueryTargetRow
}

func (f fakeQueryTargetRepo) ListQueryTargets(_ context.Context, q model.QueryTargetListQuery) ([]model.QueryTarget, int, error) {
	out := make([]model.QueryTarget, 0, len(f.targets))
	for _, row := range f.targets {
		if q.TargetID != 0 && row.target.ResourceID != q.TargetID {
			continue
		}
		if len(q.TargetIDs) > 0 && !containsUint64(q.TargetIDs, row.target.ResourceID) {
			continue
		}
		if q.Engine != "" && !strings.EqualFold(row.target.ConnectionContext.Engine, q.Engine) {
			continue
		}
		if q.EnvironmentID != 0 && row.environmentID != q.EnvironmentID {
			continue
		}
		if q.Q != "" {
			lq := strings.ToLower(q.Q)
			portStr := fmt.Sprintf("%d", row.target.ConnectionContext.Port)
			if !strings.Contains(strings.ToLower(row.target.ResourceName), lq) &&
				!strings.Contains(strings.ToLower(row.target.DisplayName), lq) &&
				!strings.Contains(strings.ToLower(row.target.ConnectionContext.Engine), lq) &&
				!strings.Contains(strings.ToLower(row.target.ConnectionContext.Host), lq) &&
				!strings.Contains(strings.ToLower(row.target.ConnectionContext.Environment), lq) &&
				!strings.Contains(strings.ToLower(row.target.ConnectionContext.Owner), lq) &&
				!strings.Contains(strings.ToLower(row.target.ConnectionContext.ClusterName), lq) &&
				!strings.Contains(portStr, q.Q) {
				continue
			}
		}
		out = append(out, row.target)
	}

	total := len(out)
	if q.Page > 0 && q.PageSize > 0 {
		offset := (q.Page - 1) * q.PageSize
		if offset >= total {
			return []model.QueryTarget{}, total, nil
		}
		end := offset + q.PageSize
		if end > total {
			end = total
		}
		return out[offset:end], total, nil
	}
	return out, total, nil
}

func queryTargetSeed() []fakeQueryTargetRow {
	return []fakeQueryTargetRow{
		{
			environmentID: 1,
			target: model.QueryTarget{
				ResourceID: 22, ResourceName: "analytics-ch-node-01-prod", DisplayName: "Analytics ClickHouse Node 01 Production", ResourceType: model.ResourceTypeDatabaseInstance,
				ConnectionContext: model.QueryTargetConnectionContext{Environment: "Production", Owner: "DBA Team", Engine: "clickhouse", Host: "prod-ch-host-01.internal", Port: 8123, ClusterID: 14, ClusterName: "Analytics ClickHouse Cluster Production"},
			},
		},
		{
			environmentID: 1,
			target: model.QueryTarget{
				ResourceID: 23, ResourceName: "order-mysql-node-01-prod", DisplayName: "Order MySQL Node 01 Production", ResourceType: model.ResourceTypeDatabaseInstance,
				ConnectionContext: model.QueryTargetConnectionContext{Environment: "Production", Owner: "DBA Team", Engine: "mysql", Host: "prod-mysql-host-01.internal", Port: 3306, ClusterID: 4, ClusterName: "Order MySQL Cluster Production"},
			},
		},
		{
			environmentID: 2,
			target: model.QueryTarget{
				ResourceID: 24, ResourceName: "session-redis-staging", DisplayName: "Session Redis Staging", ResourceType: model.ResourceTypeDatabaseInstance,
				ConnectionContext: model.QueryTargetConnectionContext{Environment: "Staging", Owner: "Platform Team", Engine: "redis", Host: "staging-redis.internal", Port: 6379},
			},
		},
		{
			environmentID: 2,
			target: model.QueryTarget{
				ResourceID: 25, ResourceName: "profile-mongodb-staging", DisplayName: "Profile MongoDB Staging", ResourceType: model.ResourceTypeDatabaseInstance,
				ConnectionContext: model.QueryTargetConnectionContext{Environment: "Staging", Owner: "Platform Team", Engine: "mongodb", Host: "staging-mongo.internal", Port: 27017},
			},
		},
		{
			environmentID: 1,
			target: model.QueryTarget{
				ResourceID: 26, ResourceName: "legacy-oracle-node-prod", DisplayName: "Legacy Oracle Node Production", ResourceType: model.ResourceTypeDatabaseInstance,
				ConnectionContext: model.QueryTargetConnectionContext{Environment: "Production", Owner: "DBA Team", Engine: "oracle", Host: "prod-oracle.internal", Port: 1521},
			},
		},
		{
			environmentID: 1,
			target: model.QueryTarget{
				ResourceID: 27, ResourceName: "order-mysql-node-02-prod", DisplayName: "Order MySQL Node 02 Production", ResourceType: model.ResourceTypeDatabaseInstance,
				ConnectionContext: model.QueryTargetConnectionContext{Environment: "Production", Owner: "DBA Team", Engine: "mysql", Host: "", Port: 3306, ClusterID: 4, ClusterName: "Order MySQL Cluster Production"},
			},
		},
	}
}

// fakeCredentialMetadataStore is an in-memory QueryCredentialMetadataStore for
// the generic test server. It stores metadata only — never a DSN — and records
// audit calls so the Phase 38A credential routes are exercisable in test
// contexts. A not-found returns sql.ErrNoRows so the service classifies it as
// missing_metadata (mirroring the real repository); the write/delete methods
// apply metadata + audit together (atomic from the service's perspective).
type fakeCredentialMetadataStore struct {
	metadata map[[2]interface{}]model.QueryCredentialMetadata
	audits   int
}

// credentialKey mirrors the composite connection key (resource_id,
// database_name): ” is the legacy MySQL/TiDB row, non-empty a PG row.
func credentialKey(resourceID uint64, databaseName string) [2]interface{} {
	return [2]interface{}{resourceID, databaseName}
}

func (f *fakeCredentialMetadataStore) InsertAuditEvent(_ context.Context, _, _ uint64, _, _ string) error {
	f.audits++
	return nil
}

func (f *fakeCredentialMetadataStore) GetCredential(_ context.Context, rid uint64, databaseName string) (model.QueryCredentialMetadata, error) {
	if m, ok := f.metadata[credentialKey(rid, databaseName)]; ok {
		return m, nil
	}
	return model.QueryCredentialMetadata{}, sql.ErrNoRows
}

func (f *fakeCredentialMetadataStore) UpsertCredentialMetadataWithAudit(_ context.Context, m model.QueryCredentialMetadata, _ uint64, _, _ string) error {
	if f.metadata == nil {
		f.metadata = map[[2]interface{}]model.QueryCredentialMetadata{}
	}
	f.metadata[credentialKey(m.ResourceID, m.DatabaseName)] = m
	f.audits++
	return nil
}

func (f *fakeCredentialMetadataStore) DeleteCredentialMetadataWithAudit(_ context.Context, rid uint64, databaseName string, _ uint64, _, _ string) error {
	delete(f.metadata, credentialKey(rid, databaseName))
	f.audits++
	return nil
}

type fakeQuerySchema struct{}

func (f *fakeQuerySchema) SearchCatalog(_ context.Context, _ uint64, _ *service.QueryTargetService, _ uint64, _ string) (model.SchemaCatalogSearchResponse, error) {
	return model.SchemaCatalogSearchResponse{}, nil
}

func (f *fakeQuerySchema) ListDatabases(_ context.Context, _, targetID uint64, _, _ string, _, _ int, _, _ bool) (model.DatabaseListResponse, error) {
	return model.DatabaseListResponse{
		TargetResourceID: int64(targetID),
		Items:            []model.DatabaseSummary{{Name: "testdb"}},
		PageInfo:         model.NewPageInfo(1, 50, 1),
	}, nil
}

func (f *fakeQuerySchema) ListSchemas(_ context.Context, _, targetID uint64, database, _ string, _, _ int, _ bool) (model.SchemaListResponse, error) {
	return model.SchemaListResponse{
		TargetResourceID: int64(targetID),
		Database:         database,
		Items:            []model.SchemaSummary{},
		PageInfo:         model.NewPageInfo(1, 50, 0),
	}, nil
}

func (f *fakeQuerySchema) ListObjects(_ context.Context, _, targetID uint64, database, _, _, _ string, _, _ int, _ bool) (model.ObjectListResponse, error) {
	return model.ObjectListResponse{
		TargetResourceID: int64(targetID),
		Database:         database,
		Items:            []model.ObjectSummary{{Database: database, Name: "users", Kind: model.ObjectKindTable}},
		PageInfo:         model.NewPageInfo(1, 50, 1),
	}, nil
}

func (f *fakeQuerySchema) GetObjectDetails(_ context.Context, _, targetID uint64, database, _, name, kind string, _ bool) (model.ObjectDetailResponse, error) {
	return model.ObjectDetailResponse{
		TargetResourceID: int64(targetID),
		Database:         database,
		Name:             name,
		Kind:             model.ObjectKind(kind),
		Columns:          []model.ColumnDetail{{Name: "id", DatabaseType: "BIGINT", OrdinalPosition: 1, PrimaryKey: true}},
	}, nil
}

func (f *fakeQuerySchema) GetTableDefinition(_ context.Context, _, targetID uint64, database, _, name string) (model.TableDefinitionResponse, error) {
	return model.TableDefinitionResponse{
		TargetResourceID: int64(targetID),
		Database:         database,
		Name:             name,
		Kind:             model.ObjectKindTable,
		Dialect:          "mysql",
		Definition:       "CREATE TABLE `" + name + "` (id BIGINT PRIMARY KEY)",
		Truncated:        false,
	}, nil
}

func (f *fakeQuerySchema) GetRelationshipMap(_ context.Context, _, targetID uint64, database, _, name string, _ bool) (model.RelationshipMapResponse, error) {
	return model.RelationshipMapResponse{
		TargetResourceID: int64(targetID),
		Root: model.RelationshipMapNode{
			ID:       "n0",
			Database: database,
			Name:     name,
			Kind:     model.ObjectKindTable,
			Role:     model.RelationshipMapRoleRoot,
		},
		Nodes: []model.RelationshipMapNode{{
			ID:       "n0",
			Database: database,
			Name:     name,
			Kind:     model.ObjectKindTable,
			Role:     model.RelationshipMapRoleRoot,
		}},
		Edges:     []model.RelationshipMapEdge{},
		Truncated: false,
	}, nil
}

type fakeQueryDisclosure struct{}

func (f *fakeQueryDisclosure) ListPolicies(_ context.Context, _ uint64) ([]model.ResultDisclosurePolicy, error) {
	return []model.ResultDisclosurePolicy{}, nil
}

func (f *fakeQueryDisclosure) CreatePolicy(_ context.Context, _ model.ResultDisclosurePolicyUpsertRequest) (uint64, error) {
	return 1, nil
}

func (f *fakeQueryDisclosure) UpdatePolicy(_ context.Context, _ model.ResultDisclosurePolicyUpsertRequest) error {
	return nil
}

func (f *fakeQueryDisclosure) DeletePolicy(_ context.Context, _ uint64, _, _, _, _ string) error {
	return nil
}

func (f *fakeQueryDisclosure) BulkUpsertPoliciesWithAudit(_ context.Context, _ uint64, req model.ResultDisclosurePolicyBulkRequest) (model.ResultDisclosurePolicyBulkResponse, error) {
	return model.ResultDisclosurePolicyBulkResponse{
		TargetResourceID: req.TargetResourceID,
		DatabaseName:     req.DatabaseName,
		SchemaName:       req.SchemaName,
		Upserted:         len(req.Items),
		Total:            len(req.Items),
	}, nil
}

type fakeSavedStatementService struct {
	listResp   model.QuerySavedStatementListResponse
	createResp model.QuerySavedStatement
	createReq  model.QuerySavedStatementCreateRequest
	updateReq  model.QuerySavedStatementUpdateRequest
	listQuery  string
	listDB     string
}

func (f *fakeSavedStatementService) List(_ context.Context, _ service.AuthenticatedUser, _ uint64, q, database string, _, _ int) (model.QuerySavedStatementListResponse, error) {
	f.listQuery = q
	f.listDB = database
	return f.listResp, nil
}

func (f *fakeSavedStatementService) Create(_ context.Context, _ service.AuthenticatedUser, _ uint64, req model.QuerySavedStatementCreateRequest) (model.QuerySavedStatement, error) {
	f.createReq = req
	return f.createResp, nil
}

func (f *fakeSavedStatementService) Update(_ context.Context, _ service.AuthenticatedUser, _, _ uint64, req model.QuerySavedStatementUpdateRequest) error {
	f.updateReq = req
	return nil
}

func (f *fakeSavedStatementService) Delete(_ context.Context, _ service.AuthenticatedUser, _, _ uint64) error {
	return nil
}

func NewTestServer() *TestServer {
	archivedAt := time.Date(2026, 4, 11, 22, 0, 0, 0, time.UTC)
	archiveReason := "retired"
	healthObservedAt := time.Date(2026, 4, 11, 19, 55, 0, 0, time.UTC)
	healthyOverride := model.HealthStatusHealthy
	resourceRepo := &fakeResourceRepo{
		effectiveValues: map[uint64]map[string]model.EffectiveValue{},
		resources: map[uint64]model.Resource{
			1:  {ID: 1, ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "mysql", Name: "order-mysql-prod", DisplayName: "Order MySQL Prod", EnvironmentID: 1, OwnerID: 2, LifecycleStatus: "running", HealthStatus: "healthy", HealthFreshness: model.HealthFreshnessFresh, HealthObservedAt: &healthObservedAt, HealthObserver: "prometheus", ManualHealthOverride: &healthyOverride, Source: "manual", ExternalID: "ext-order-mysql", Labels: map[string]string{"team": "order", "engine": "label-does-not-count"}, CreatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC)},
			2:  {ID: 2, ResourceType: model.ResourceTypeHost, ResourceSubtype: "vm", Name: "prod-host-01", DisplayName: "Prod Host 01", EnvironmentID: 2, OwnerID: 3, LifecycleStatus: "degraded", HealthStatus: "warning", Source: "manual", ExternalID: "ext-prod-host", Labels: map[string]string{"team": "platform"}, CreatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC)},
			3:  {ID: 3, ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "mysql", Name: "order-mysql-prod", DisplayName: "Order MySQL Prod", EnvironmentID: 1, OwnerID: 2, LifecycleStatus: "running", HealthStatus: "healthy", Source: "manual", Aliases: []string{"order-mysql-primary"}, Labels: map[string]string{"team": "order"}, ClusterId: ptrUint64(4), CreatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC)},
			4:  {ID: 4, ResourceType: model.ResourceTypeDatabaseCluster, ResourceSubtype: "mysql", Name: "order-mysql-cluster-prod", DisplayName: "Order MySQL Cluster Prod", EnvironmentID: 1, OwnerID: 2, LifecycleStatus: "running", HealthStatus: "healthy", Source: "manual", Labels: map[string]string{"team": "order"}, CreatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC)},
			5:  {ID: 5, ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "order-api-prod", DisplayName: "Order API Prod", EnvironmentID: 1, OwnerID: 3, LifecycleStatus: "running", HealthStatus: "healthy", Source: "manual", Labels: map[string]string{"team": "order"}, CreatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC)},
			6:  {ID: 6, ResourceType: model.ResourceTypeHost, ResourceSubtype: "vm", Name: "prod-db-host-01", DisplayName: "Prod DB Host 01", EnvironmentID: 1, OwnerID: 3, LifecycleStatus: "running", HealthStatus: "healthy", Source: "manual", Labels: map[string]string{"team": "platform"}, CreatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC)},
			7:  {ID: 7, ResourceType: model.ResourceTypeHost, ResourceSubtype: "vm", Name: "bare-host", DisplayName: "Bare Host", EnvironmentID: 1, OwnerID: 3, LifecycleStatus: "running", HealthStatus: "healthy", Source: "manual", Labels: map[string]string{}, CreatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC)},
			8:  {ID: 8, ResourceType: model.ResourceTypeHost, ResourceSubtype: "vm", Name: "archived-host", DisplayName: "Archived Host", EnvironmentID: 1, OwnerID: 3, LifecycleStatus: "decommissioned", HealthStatus: "unknown", Source: "manual", Labels: map[string]string{}, CreatedAt: time.Date(2026, 4, 11, 19, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 4, 11, 19, 0, 0, 0, time.UTC), ArchivedAt: &archivedAt, ArchiveReason: &archiveReason},
			9:  {ID: 9, ResourceType: model.ResourceTypeDatabaseCluster, ResourceSubtype: "clickhouse", Name: "analytics-ch-cluster-prod", DisplayName: "Analytics ClickHouse Cluster Production", EnvironmentID: 1, OwnerID: 2, LifecycleStatus: "running", HealthStatus: "healthy", Source: "manual", Labels: map[string]string{"team": "analytics"}, DatabaseOperationalSummary: &model.DatabaseOperationalSummary{MemberCount: 2, CriticalMemberCount: 1, WarningMemberCount: 0, StoppedMemberCount: 0, DegradedMemberCount: 0, UnknownRoleCount: 0, PrimaryMemberCount: 0, ReplicaMemberCount: 2, WorstMemberID: ptrInt64(10), WorstMemberName: "Analytics ClickHouse Node 02", WorstMemberStatus: "critical"}, CreatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC)},
			10: {ID: 10, ResourceType: model.ResourceTypeDatabaseProxy, ResourceSubtype: "proxysql", Name: "order-proxy-prod", DisplayName: "Order Proxy Prod", EnvironmentID: 1, OwnerID: 2, LifecycleStatus: "running", HealthStatus: "healthy", Source: "manual", Labels: map[string]string{"team": "order"}, CreatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC)},
		},
		listOrder: []uint64{1, 2, 8, 9},
		profiles: map[uint64]*model.ResourceProfileResponse{
			3: {ResourceID: 3, ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "mysql", Profile: map[string]any{"engine": "mysql", "version": "8.0.36", "host": "prod-db-host-01.internal", "port": 3306, "role": "primary"}},
			4: {ResourceID: 4, ResourceType: model.ResourceTypeDatabaseCluster, ResourceSubtype: "mysql", Profile: map[string]any{"engine": "mysql", "topologyMode": "primary-replica", "primaryEndpoint": "order-mysql-cluster-prod.internal:3306"}},
			5: {ResourceID: 5, ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Profile: map[string]any{"systemName": "order-api", "repositoryUrl": "https://example.com/repos/order-api", "runtimeEnv": "kubernetes"}},
			6: {ResourceID: 6, ResourceType: model.ResourceTypeHost, ResourceSubtype: "vm", Profile: map[string]any{"hostname": "prod-db-host-01.internal", "ipAddress": "10.0.10.21", "osName": "Ubuntu 24.04"}},
		},
		now: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC),
	}

	relationRepo := &fakeRelationRepo{
		resources: resourceRepo,
		relations: map[uint64]model.ResourceRelation{
			1: {ID: 1, FromResourceID: 5, ToResourceID: 3, RelationType: model.RelationTypeDependsOn, CreatedAt: time.Date(2026, 4, 11, 21, 0, 0, 0, time.UTC)},
			2: {ID: 2, FromResourceID: 3, ToResourceID: 4, RelationType: model.RelationTypeMemberOf, CreatedAt: time.Date(2026, 4, 11, 21, 1, 0, 0, time.UTC)},
			3: {ID: 3, FromResourceID: 3, ToResourceID: 6, RelationType: model.RelationTypeRunsOn, CreatedAt: time.Date(2026, 4, 11, 21, 2, 0, 0, time.UTC)},
		},
		order: []uint64{1, 2, 3},
		now:   time.Date(2026, 4, 11, 21, 0, 0, 0, time.UTC),
	}

	topologyRepo := &fakeTopologyRepo{resources: resourceRepo, relations: relationRepo}
	profileSvc := service.NewProfileService(resourceRepo, resourceRepo)

	queryTargetRepo := fakeQueryTargetRepo{targets: queryTargetSeed()}
	credentialStore := &fakeCredentialMetadataStore{}

	deps := Dependencies{
		ResourceService: service.NewResourceService(resourceRepo, relationRepo),
		RelationService: service.NewRelationService(relationRepo),
		TopologyService: service.NewTopologyService(topologyRepo),
		AuditService:    service.NewAuditService(fakeAuditRepo{}),
		AuthService: service.NewAuthService(memoryuser.New(
			model.UserCredential{
				ID: 1, Email: "admin@example.com", RoleName: "admin",
				PasswordHash: "fcf730b6d95236ecd3c9fc2d92d7b6b2bb061514961aec041d6c7a7192f592e4",
				IsActive:     true, AuthorizationVersion: 1,
			},
			model.UserCredential{ID: 7, RoleName: "editor", IsActive: true, AuthorizationVersion: 1},
			model.UserCredential{ID: 42, RoleName: "admin", IsActive: true, AuthorizationVersion: 1},
			model.UserCredential{ID: 43, RoleName: "viewer", IsActive: true, AuthorizationVersion: 1},
		), "test-secret"),
		EnvironmentService:         service.NewEnvironmentService(fakeEnvironmentRepo{}),
		OwnerService:               service.NewOwnerService(fakeOwnerRepo{}),
		RoleService:                service.NewRoleService(fakeRoleRepo{}),
		ResourceTypeService:        service.NewResourceTypeService(fakeResourceTypeRepo{}),
		RelationTypeService:        service.NewRelationTypeService(fakeRelationTypeRepo{}),
		LifecycleStatusService:     service.NewLifecycleStatusService(fakeLifecycleStatusRepo{}),
		HealthStatusService:        service.NewHealthStatusService(fakeHealthStatusRepo{}),
		ResourceSubtypeService:     service.NewResourceSubtypeService(),
		ProfileService:             profileSvc,
		QueryTargetService:         service.NewQueryTargetService(queryTargetRepo),
		QueryCredentialService:     service.NewQueryCredentialService(queryTargetRepo, credentialStore, service.NewEnvCredentialResolver()),
		QuerySchemaService:         &fakeQuerySchema{},
		QueryDisclosureService:     &fakeQueryDisclosure{},
		QuerySavedStatementService: &fakeSavedStatementService{},
		QueryExecutionAuth: QueryExecutionAuthConfig{
			Clock: func() time.Time { return time.Date(2026, 6, 22, 8, 0, 0, 0, time.UTC) },
		},
	}

	// Mint the test admin bearer credential directly instead of running
	// 64 MiB Argon2id password migration inside every NewTestServer() setup;
	// auth_handler_test.go and auth_service_test.go still exercise Login().
	token := signTestBearerToken("test-secret", 1, 1, time.Now())
	return &TestServer{Router: authenticatedTestRouter(NewRouter(deps), token), deps: deps, resourceRepo: resourceRepo}
}

func signTestBearerToken(secret string, userID, authzVersion uint64, issuedAt time.Time) string {
	payload := fmt.Sprintf("%d:%d:%d", userID, authzVersion, issuedAt.Unix())
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	signature := hex.EncodeToString(mac.Sum(nil))
	return base64.RawURLEncoding.EncodeToString([]byte(payload + ":" + signature))
}

func authenticatedTestRouter(next http.Handler, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" && testRouteNeedsDefaultActor(r.URL.Path) {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		next.ServeHTTP(w, r)
	})
}

func testRouteNeedsDefaultActor(path string) bool {
	if strings.HasPrefix(path, "/admin/ingestions/") {
		return true
	}
	if path == "/resources" || strings.HasPrefix(path, "/resources/") || path == "/resource-relations" || strings.HasPrefix(path, "/resource-relations/") || strings.HasPrefix(path, "/environments/") {
		return true
	}
	switch path {
	case "/audit-events", "/environments", "/owners", "/roles", "/resource-types", "/relation-types", "/lifecycle-statuses", "/health-statuses", "/resource-subtypes", "/query-targets":
		return true
	default:
		return false
	}
}

type fakeEnvironmentRepo struct{}

func (fakeEnvironmentRepo) ListEnvironments() ([]model.Environment, error) {
	return []model.Environment{{ID: 1, Name: "Production", Slug: "prod", Description: "Production environment", CreatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC)}, {ID: 2, Name: "Staging", Slug: "staging", Description: "Staging environment", CreatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC)}}, nil
}

type fakeOwnerRepo struct{}

func (fakeOwnerRepo) ListOwners() ([]model.Owner, error) {
	return []model.Owner{{ID: 1, Name: "Platform Team", Email: "platform@example.com", CreatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC)}, {ID: 2, Name: "DBA Team", Email: "dba@example.com", CreatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC)}}, nil
}

type fakeRoleRepo struct{}

func (fakeRoleRepo) ListRoles() ([]model.Role, error) {
	return []model.Role{{ID: 1, Name: "admin", Description: "Full platform access", CreatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC)}, {ID: 2, Name: "editor", Description: "Can manage assets and relations", CreatedAt: time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC)}}, nil
}

type fakeResourceTypeRepo struct{}

func (fakeResourceTypeRepo) ListResourceTypes() ([]model.DictionaryItem, error) {
	return model.ResourceTypeDictionary(), nil
}

type fakeRelationTypeRepo struct{}

func (fakeRelationTypeRepo) ListRelationTypes() ([]model.DictionaryItem, error) {
	return model.RelationTypeDictionary(), nil
}

type fakeLifecycleStatusRepo struct{}

func (fakeLifecycleStatusRepo) ListLifecycleStatuses() ([]model.DictionaryItem, error) {
	return model.LifecycleStatusDictionary(), nil
}

type fakeHealthStatusRepo struct{}

func (fakeHealthStatusRepo) ListHealthStatuses() ([]model.DictionaryItem, error) {
	return model.HealthStatusDictionary(), nil
}

func cloneResource(resource model.Resource) model.Resource {
	resource.Labels = cloneLabels(resource.Labels)
	resource.Aliases = append([]string(nil), resource.Aliases...)
	resource.ExternalIdentifiers = append([]model.ResourceExternalIdentifier(nil), resource.ExternalIdentifiers...)
	if resource.Origin == "" {
		resource.Origin = model.ResourceOrigin(resource.Source)
	}
	if len(resource.ExternalIdentifiers) == 0 && resource.ExternalID != "" {
		resource.ExternalIdentifiers = []model.ResourceExternalIdentifier{{System: "legacy", Value: resource.ExternalID}}
	}
	return resource
}

func containsString(slice []string, val string) bool {
	for _, s := range slice {
		if s == val {
			return true
		}
	}
	return false
}

func containsUint64(slice []uint64, val uint64) bool {
	for _, v := range slice {
		if v == val {
			return true
		}
	}
	return false
}

func cloneLabels(labels map[string]string) map[string]string {
	if labels == nil {
		return map[string]string{}
	}
	cloned := make(map[string]string, len(labels))
	for key, value := range labels {
		cloned[key] = value
	}
	return cloned
}

func cloneProfileResponse(profile *model.ResourceProfileResponse) *model.ResourceProfileResponse {
	if profile == nil {
		return nil
	}
	cloned := &model.ResourceProfileResponse{ResourceID: profile.ResourceID, ResourceType: profile.ResourceType, ResourceSubtype: profile.ResourceSubtype, Profile: make(map[string]any, len(profile.Profile))}
	for key, value := range profile.Profile {
		cloned.Profile[key] = value
	}
	return cloned
}

func ptrUint64(v uint64) *uint64 { return &v }

func ptrInt64(v int64) *int64 { return &v }
