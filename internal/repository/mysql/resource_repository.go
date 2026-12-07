// Package mysql provides MySQL-backed repository implementations.
package mysql

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type ResourceRepository struct {
	db               *sql.DB
	healthThresholds model.HealthFreshnessThresholds
}

func NewResourceRepository(db *sql.DB, thresholds ...model.HealthFreshnessThresholds) *ResourceRepository {
	repo := &ResourceRepository{db: db}
	if len(thresholds) > 0 {
		repo.healthThresholds = thresholds[0]
	}
	return repo
}

var effectiveValueFields = map[string]bool{
	"displayName": true, "lifecycleStatus": true, "healthStatus": true,
}

func validateEffectiveValueField(field string) error {
	if !effectiveValueFields[field] {
		return fmt.Errorf("%w: field %q cannot be observed or overridden", service.ErrValidationFailed, field)
	}
	return nil
}

// PutObservedValues refreshes one source without deleting evidence from other sources.
func (r *ResourceRepository) PutObservedValues(ctx context.Context, resourceID uint64, source string, values map[string]any) error {
	if strings.TrimSpace(source) == "" {
		return fmt.Errorf("%w: observation source is required", service.ErrValidationFailed)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := getResourceForUpdate(ctx, tx, resourceID); err != nil {
		return err
	}
	fields := make([]string, 0, len(values))
	for field := range values {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	for _, field := range fields {
		if err := validateEffectiveValueField(field); err != nil {
			return err
		}
		raw, err := json.Marshal(values[field])
		if err != nil {
			return fmt.Errorf("marshal observed %s: %w", field, err)
		}
		if _, err := tx.ExecContext(ctx, `insert into resource_observed_values
			(resource_id, source, field_name, field_value, observed_at) values (?, ?, ?, ?, now(6))
			on duplicate key update field_value = values(field_value), observed_at = values(observed_at)`,
			resourceID, source, field, raw); err != nil {
			return fmt.Errorf("write observed %s: %w", field, err)
		}
	}
	return tx.Commit()
}

func (r *ResourceRepository) GetEffectiveValues(ctx context.Context, resourceID uint64) (map[string]model.EffectiveValue, error) {
	rows, err := r.db.QueryContext(ctx, `select field_name, field_value, source, kind, version from (
		select field_name, field_value, source, 'observed' kind, 0 version,
			row_number() over (partition by field_name order by observed_at desc, source desc) priority
		from resource_observed_values where resource_id = ?
		union all
		select field_name, field_value, '' source, 'manual_override' kind, version, 0 priority
		from resource_manual_overrides where resource_id = ?
	) effective where priority in (0, 1) order by priority desc`, resourceID, resourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]model.EffectiveValue{}
	for rows.Next() {
		var field, raw, source, kind string
		var version uint64
		if err := rows.Scan(&field, &raw, &source, &kind, &version); err != nil {
			return nil, err
		}
		var value any
		if err := json.Unmarshal([]byte(raw), &value); err != nil {
			return nil, err
		}
		result[field] = model.EffectiveValue{Value: value, Provenance: model.ValueProvenance{Kind: kind, Source: source, Version: version}}
	}
	return result, rows.Err()
}

func (r *ResourceRepository) SetManualOverrideWithAudit(ctx context.Context, resourceID uint64, field string, value any, expectedVersion, actorUserID uint64) (uint64, error) {
	if err := validateEffectiveValueField(field); err != nil {
		return 0, err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return 0, fmt.Errorf("marshal override: %w", err)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := getResourceForUpdate(ctx, tx, resourceID); err != nil {
		return 0, err
	}
	var beforeRaw string
	var current uint64
	err = tx.QueryRowContext(ctx, `select field_value, version from resource_manual_overrides where resource_id = ? and field_name = ? for update`, resourceID, field).Scan(&beforeRaw, &current)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if current != expectedVersion {
		return 0, service.ErrResourceConflict
	}
	next := current + 1
	if _, err := tx.ExecContext(ctx, `insert into resource_manual_overrides
		(resource_id, field_name, field_value, version, updated_by, updated_at) values (?, ?, ?, ?, ?, now(6))
		on duplicate key update field_value = values(field_value), version = values(version), updated_by = values(updated_by), updated_at = values(updated_at)`,
		resourceID, field, raw, next, actorUserID); err != nil {
		return 0, err
	}
	change := model.AuditChange{Field: "override." + field, Operation: model.AuditChangeAdd, After: value}
	if current != 0 {
		var before any
		_ = json.Unmarshal([]byte(beforeRaw), &before)
		change.Operation = model.AuditChangeUpdate
		change.Before = before
	}
	if err := insertInventoryAuditTx(ctx, tx, actorUserID, resourceID, "inventory.override.updated", []model.AuditChange{change}); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return next, nil
}

func (r *ResourceRepository) ClearManualOverrideWithAudit(ctx context.Context, resourceID uint64, field string, expectedVersion, actorUserID uint64) error {
	if err := validateEffectiveValueField(field); err != nil {
		return err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := getResourceForUpdate(ctx, tx, resourceID); err != nil {
		return err
	}
	var raw string
	var current uint64
	if err := tx.QueryRowContext(ctx, `select field_value, version from resource_manual_overrides where resource_id = ? and field_name = ? for update`, resourceID, field).Scan(&raw, &current); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrResourceNotFound
		}
		return err
	}
	if current != expectedVersion {
		return service.ErrResourceConflict
	}
	if _, err := tx.ExecContext(ctx, `delete from resource_manual_overrides where resource_id = ? and field_name = ?`, resourceID, field); err != nil {
		return err
	}
	var before any
	_ = json.Unmarshal([]byte(raw), &before)
	if err := insertInventoryAuditTx(ctx, tx, actorUserID, resourceID, "inventory.override.cleared", []model.AuditChange{{Field: "override." + field, Operation: model.AuditChangeRemove, Before: before}}); err != nil {
		return err
	}
	return tx.Commit()
}

type resourceRowQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func rowExistsByID(ctx context.Context, q resourceRowQueryer, query string, id uint64) (bool, error) {
	if id == 0 {
		return false, nil
	}
	var one int
	err := q.QueryRowContext(ctx, query, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (r *ResourceRepository) EnvironmentExists(ctx context.Context, id uint64) (bool, error) {
	return rowExistsByID(ctx, r.db, `select 1 from environments where id = ?`, id)
}

func (r *ResourceRepository) OwnerExists(ctx context.Context, id uint64) (bool, error) {
	return rowExistsByID(ctx, r.db, `select 1 from owners where id = ?`, id)
}

func validateBulkReferenceIDs(ctx context.Context, q resourceRowQueryer, patch model.ResourcePatchRequest) error {
	if patch.EnvironmentID != nil {
		exists, err := rowExistsByID(ctx, q, `select 1 from environments where id = ?`, *patch.EnvironmentID)
		if err != nil {
			return err
		}
		if !exists {
			return service.ErrEnvironmentNotFound
		}
	}
	if patch.OwnerID != nil {
		exists, err := rowExistsByID(ctx, q, `select 1 from owners where id = ?`, *patch.OwnerID)
		if err != nil {
			return err
		}
		if !exists {
			return service.ErrOwnerNotFound
		}
	}
	return nil
}

// PreviewBulkResourceMutation reads the current governed resource state without writing or auditing.
func (r *ResourceRepository) PreviewBulkResourceMutation(ctx context.Context, request service.BulkResourceMutationRequest) (service.BulkResourcePreview, error) {
	if err := validateBulkResourceMutation(request); err != nil {
		return service.BulkResourcePreview{}, err
	}
	patch, _ := bulkResourcePatch(request.FieldPatch)
	refErr := validateBulkReferenceIDs(ctx, r.db, patch)
	if refErr != nil && !errors.Is(refErr, service.ErrEnvironmentNotFound) && !errors.Is(refErr, service.ErrOwnerNotFound) {
		return service.BulkResourcePreview{}, refErr
	}
	snapshots := make([]service.ResourceMutationSnapshot, 0, len(request.Targets))
	validationErrors := make(map[uint64]string, len(request.Targets))
	for _, target := range request.Targets {
		resource, err := r.getResource(ctx, target.ResourceID)
		if errors.Is(err, service.ErrResourceNotFound) {
			continue
		}
		if err != nil {
			return service.BulkResourcePreview{}, err
		}
		snapshots = append(snapshots, bulkResourceSnapshot(*resource))
		if _, err := validatedBulkResourceUpdate(*resource, patch, request.Labels); err != nil {
			validationErrors[resource.ID] = err.Error()
		} else if refErr != nil {
			validationErrors[resource.ID] = refErr.Error()
		}
	}
	preview, err := service.PreviewBulkResourceMutation(request, snapshots)
	applyBulkResourceValidationErrors(&preview, validationErrors)
	return preview, err
}

// ConfirmBulkResourceMutation locks, re-previews, writes, and audits every
// requested resource in one transaction.
func (r *ResourceRepository) ConfirmBulkResourceMutation(ctx context.Context, request service.BulkResourceMutationRequest, reviewedFingerprint string, actorUserID uint64) (service.BulkResourcePreview, error) {
	if err := validateBulkResourceMutation(request); err != nil {
		return service.BulkResourcePreview{}, err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return service.BulkResourcePreview{}, err
	}
	defer tx.Rollback()

	patch, _ := bulkResourcePatch(request.FieldPatch)
	refErr := validateBulkReferenceIDs(ctx, tx, patch)
	if refErr != nil && !errors.Is(refErr, service.ErrEnvironmentNotFound) && !errors.Is(refErr, service.ErrOwnerNotFound) {
		return service.BulkResourcePreview{}, refErr
	}
	ids := make([]uint64, len(request.Targets))
	for i, target := range request.Targets {
		ids[i] = target.ResourceID
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	resources := make(map[uint64]model.Resource, len(ids))
	inputs := make(map[uint64]model.ResourceUpdateInput, len(ids))
	validationErrors := make(map[uint64]string, len(ids))
	snapshots := make([]service.ResourceMutationSnapshot, 0, len(ids))
	for _, id := range ids {
		resource, err := getResourceForUpdate(ctx, tx, id)
		if errors.Is(err, service.ErrResourceNotFound) {
			return service.BulkResourcePreview{}, fmt.Errorf("%w: resource %d is missing", service.ErrBulkResourceMutationConflict, id)
		}
		if err != nil {
			return service.BulkResourcePreview{}, err
		}
		resources[id] = *resource
		current := []model.Resource{*resource}
		if err := r.attachHealthObservationsWith(ctx, tx, current); err != nil {
			return service.BulkResourcePreview{}, err
		}
		snapshots = append(snapshots, bulkResourceSnapshot(current[0]))
		input, err := validatedBulkResourceUpdate(*resource, patch, request.Labels)
		if err != nil {
			validationErrors[id] = err.Error()
		} else if refErr != nil {
			validationErrors[id] = refErr.Error()
		} else {
			inputs[id] = input
		}
	}
	preview, err := service.PreviewBulkResourceMutation(request, snapshots)
	if err != nil {
		return service.BulkResourcePreview{}, err
	}
	applyBulkResourceValidationErrors(&preview, validationErrors)
	for _, item := range preview.Items {
		if item.Conflict || len(item.Errors) != 0 {
			return preview, fmt.Errorf("%w: preview rejected for resource %d", service.ErrBulkResourceMutationConflict, item.ResourceID)
		}
	}
	if preview.Fingerprint != reviewedFingerprint {
		return preview, fmt.Errorf("%w: fingerprint mismatch", service.ErrBulkResourceMutationConflict)
	}

	for _, id := range ids {
		before := resources[id]
		itemInput := inputs[id]
		updated, err := updateResourceTx(ctx, tx, id, itemInput)
		if err != nil {
			return preview, err
		}
		changes := resourceAuditChanges(before, itemInput)
		if err := insertInventoryAuditTx(ctx, tx, actorUserID, id, "inventory.resource.bulk_updated", changes); err != nil {
			return preview, err
		}
		resources[id] = *updated
	}
	if err := tx.Commit(); err != nil {
		return preview, err
	}
	return preview, nil
}

func validateBulkResourceMutation(request service.BulkResourceMutationRequest) error {
	if err := service.ValidateBulkResourceMutation(request); err != nil {
		return fmt.Errorf("%w: %v", service.ErrValidationFailed, err)
	}
	if _, err := bulkResourcePatch(request.FieldPatch); err != nil {
		return fmt.Errorf("%w: %v", service.ErrValidationFailed, err)
	}
	return nil
}

func bulkResourceSnapshot(resource model.Resource) service.ResourceMutationSnapshot {
	return service.ResourceMutationSnapshot{
		ID:      resource.ID,
		Version: resource.UpdatedAt.UTC().Format(time.RFC3339Nano),
		Fields: map[string]any{
			"name": resource.Name, "resourceSubtype": resource.ResourceSubtype,
			"displayName": resource.DisplayName, "environmentId": resource.EnvironmentID,
			"ownerId": resource.OwnerID, "lifecycleStatus": resource.LifecycleStatus,
			"healthStatus": resource.HealthStatus, "externalId": resource.ExternalID,
		},
		Labels: resource.Labels,
	}
}

func bulkResourcePatch(fields map[string]any) (model.ResourcePatchRequest, error) {
	encoded, err := json.Marshal(fields)
	if err != nil {
		return model.ResourcePatchRequest{}, err
	}
	var fieldsPatch struct {
		Name            *string                `json:"name"`
		ResourceSubtype *string                `json:"resourceSubtype"`
		DisplayName     *string                `json:"displayName"`
		EnvironmentID   *uint64                `json:"environmentId"`
		OwnerID         *uint64                `json:"ownerId"`
		LifecycleStatus *model.LifecycleStatus `json:"lifecycleStatus"`
		HealthStatus    *model.HealthStatus    `json:"healthStatus"`
		ExternalID      *string                `json:"externalId"`
	}
	decoder := json.NewDecoder(strings.NewReader(string(encoded)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fieldsPatch); err != nil {
		return model.ResourcePatchRequest{}, err
	}
	return model.ResourcePatchRequest{
		Name: fieldsPatch.Name, ResourceSubtype: fieldsPatch.ResourceSubtype,
		DisplayName: fieldsPatch.DisplayName, EnvironmentID: fieldsPatch.EnvironmentID,
		OwnerID: fieldsPatch.OwnerID, LifecycleStatus: fieldsPatch.LifecycleStatus,
		HealthStatus: fieldsPatch.HealthStatus, ExternalID: fieldsPatch.ExternalID,
	}, nil
}

func validatedBulkResourceUpdate(resource model.Resource, patch model.ResourcePatchRequest, operations service.LabelOperations) (model.ResourceUpdateInput, error) {
	if len(operations.Add)+len(operations.Update)+len(operations.Remove) != 0 {
		labels := make(map[string]string, len(resource.Labels)+len(operations.Add))
		for key, value := range resource.Labels {
			labels[key] = value
		}
		for key, value := range operations.Add {
			labels[key] = value
		}
		for key, value := range operations.Update {
			labels[key] = value
		}
		for _, key := range operations.Remove {
			delete(labels, key)
		}
		patch.Labels = &labels
	}
	return service.ValidateResourceUpdate(resource, patch)
}

func applyBulkResourceValidationErrors(preview *service.BulkResourcePreview, validationErrors map[uint64]string) {
	for i := range preview.Items {
		if message := validationErrors[preview.Items[i].ResourceID]; message != "" {
			preview.Items[i].Errors = append(preview.Items[i].Errors, message)
			preview.Confirmable = false
		}
	}
}

const resourceColumns = `id, resource_type, resource_subtype, name, display_name,
       environment_id, owner_id, lifecycle_status, health_status,
       origin, labels, created_at, updated_at,
       archived_at, archived_by, archive_reason`

func (r *ResourceRepository) ListResources(ctx context.Context, q model.ResourceListQuery) ([]model.Resource, int, error) {
	var conds []string
	var args []any

	if len(q.ResourceTypes) > 0 {
		ph := buildInClause(len(q.ResourceTypes))
		conds = append(conds, "r.resource_type in ("+ph+")")
		for _, v := range q.ResourceTypes {
			args = append(args, v)
		}
	}
	if len(q.EnvironmentIDs) > 0 {
		ph := buildInClause(len(q.EnvironmentIDs))
		conds = append(conds, "r.environment_id in ("+ph+")")
		for _, v := range q.EnvironmentIDs {
			args = append(args, v)
		}
	}
	if len(q.LifecycleStatus) > 0 {
		ph := buildInClause(len(q.LifecycleStatus))
		conds = append(conds, "r.lifecycle_status in ("+ph+")")
		for _, v := range q.LifecycleStatus {
			args = append(args, v)
		}
	}
	if len(q.ResourceSubtypes) > 0 {
		ph := buildInClause(len(q.ResourceSubtypes))
		conds = append(conds, "r.resource_subtype in ("+ph+")")
		for _, v := range q.ResourceSubtypes {
			args = append(args, v)
		}
	}
	if q.OwnerID != nil {
		conds = append(conds, "r.owner_id = ?")
		args = append(args, *q.OwnerID)
	}
	for _, label := range q.LabelFilters {
		if label.Value == "" {
			conds = append(conds, "json_contains(json_keys(r.labels), json_quote(?))")
			args = append(args, label.Key)
			continue
		}
		conds = append(conds, "json_contains(r.labels, json_object(?, ?))")
		args = append(args, label.Key, label.Value)
	}
	if q.Query != "" {
		pattern := "%" + escapeLike(q.Query) + "%"
		conds = append(conds, `(r.name like ? or r.display_name like ?
			or exists (select 1 from resource_aliases ra where ra.resource_id = r.id and ra.alias like ? escape '\\')
			or exists (select 1 from resource_external_identifiers rei where rei.resource_id = r.id and rei.external_value like ? escape '\\')
			or exists (select 1 from resource_profiles_host p where p.resource_id = r.id and (p.hostname like ? escape '\\' or p.ip_address like ? escape '\\'))
			or exists (select 1 from resource_profiles_database_instance p where p.resource_id = r.id and p.host like ? escape '\\')
			or exists (select 1 from resource_profiles_database_cluster p where p.resource_id = r.id and p.primary_endpoint like ? escape '\\')
			or exists (select 1 from resource_profiles_domain_name p where p.resource_id = r.id and p.fqdn like ? escape '\\')
			or exists (select 1 from resource_profiles_virtual_ip p where p.resource_id = r.id and p.ip_address like ? escape '\\')
			or exists (select 1 from resource_profiles_database_proxy p where p.resource_id = r.id and p.host like ? escape '\\')
			or exists (select 1 from resource_profiles_control_plane_component p where p.resource_id = r.id and p.endpoint like ? escape '\\'))`)
		args = append(args, pattern, pattern, pattern, pattern, pattern, pattern, pattern, pattern, pattern, pattern, pattern, pattern)
	}

	if q.ArchivedOnly {
		conds = append(conds, "r.archived_at is not null")
	} else if !q.IncludeArchived {
		conds = append(conds, "r.archived_at is null")
	}

	where := ""
	if len(conds) > 0 {
		where = "where " + strings.Join(conds, " and ")
	}

	filterEffectiveHealth := len(q.HealthStatuses) > 0
	var total int
	if !filterEffectiveHealth {
		countQuery := "select count(*) from resources r " + where
		if err := r.db.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("count resources: %w", err)
		}
	}

	offset := (q.Page - 1) * q.PageSize
	dataQuery := `select r.id, r.resource_type, r.resource_subtype, r.name, r.display_name,
       r.environment_id, r.owner_id, r.lifecycle_status, r.health_status,
       r.origin, r.labels, r.created_at, r.updated_at,
       r.archived_at, r.archived_by, r.archive_reason,
       (select rr.to_resource_id from resource_relations rr
        where rr.from_resource_id = r.id and rr.relation_type = 'member_of'
        limit 1) as cluster_id
from resources r ` + where + " order by r.name"

	dataArgs := args
	if !filterEffectiveHealth {
		dataQuery += " limit ? offset ?"
		dataArgs = append(dataArgs, q.PageSize, offset)
	}
	rows, err := r.db.QueryContext(ctx, dataQuery, dataArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	items, err := scanListedResources(rows)
	if err != nil {
		return nil, 0, err
	}
	if err := attachResourceIdentities(ctx, r.db, items); err != nil {
		return nil, 0, err
	}
	if err := r.attachProfileSummaries(ctx, items); err != nil {
		return nil, 0, err
	}

	if err := r.attachHealthObservations(ctx, items); err != nil {
		return nil, 0, err
	}
	if filterEffectiveHealth {
		// ponytail: effective-health filtering scans matched inventory rows in Go;
		// move health derivation to an indexed read model if inventory scale makes this measurable.
		filtered := items[:0]
		for _, item := range items {
			if containsHealthStatus(q.HealthStatuses, item.HealthStatus) {
				filtered = append(filtered, item)
			}
		}
		total = len(filtered)
		if offset >= total {
			items = []model.Resource{}
		} else {
			end := min(offset+q.PageSize, total)
			items = filtered[offset:end]
		}
	}
	if err := r.attachCollectorPresence(ctx, items); err != nil {
		return nil, 0, err
	}
	if err := r.attachDatabaseOperationalSummaries(ctx, items); err != nil {
		return nil, 0, err
	}

	return items, total, nil
}

func containsHealthStatus(statuses []string, status string) bool {
	for _, candidate := range statuses {
		if candidate == status {
			return true
		}
	}
	return false
}

// buildInClause returns a parameterized placeholder string like "?, ?, ?" for n values.
func buildInClause(n int) string {
	if n <= 0 {
		return ""
	}
	placeholders := make([]string, n)
	for i := range n {
		placeholders[i] = "?"
	}
	return strings.Join(placeholders, ", ")
}

func uint64Args(ids []uint64) []any {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return args
}

func (r *ResourceRepository) GetResource(id uint64) (*model.Resource, error) {
	return r.GetResourceContext(context.Background(), id)
}

func (r *ResourceRepository) GetResourceContext(ctx context.Context, id uint64) (*model.Resource, error) {
	resource, err := r.getResource(ctx, id)
	if err != nil {
		return nil, err
	}
	if resource.ResourceType == model.ResourceTypeService && slices.Contains(resource.ExternalIdentifiers, gitServiceIdentity) {
		resource.GitServiceCatalog, err = r.getGitServiceCatalog(ctx, id)
		if err != nil {
			return nil, err
		}
	}
	items := []model.Resource{*resource}
	if err := r.attachCollectorPresence(ctx, items); err != nil {
		return nil, err
	}
	return &items[0], nil
}

func (r *ResourceRepository) GetResourcesByIDs(ids []uint64) (map[uint64]*model.Resource, error) {
	return r.GetResourcesByIDsContext(context.Background(), ids)
}

func (r *ResourceRepository) GetResourcesByIDsContext(ctx context.Context, ids []uint64) (map[uint64]*model.Resource, error) {
	if len(ids) == 0 {
		return map[uint64]*model.Resource{}, nil
	}
	args := uint64Args(ids)
	query := `select r.id, r.resource_type, r.resource_subtype, r.name, r.display_name,
       r.environment_id, r.owner_id, r.lifecycle_status, r.health_status,
       r.origin, r.labels, r.created_at, r.updated_at,
       r.archived_at, r.archived_by, r.archive_reason,
       (select rr.to_resource_id from resource_relations rr
        where rr.from_resource_id = r.id and rr.relation_type = 'member_of'
        limit 1) as cluster_id
from resources r where r.id in (` + buildInClause(len(ids)) + `)`
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items, err := scanListedResources(rows)
	if err != nil {
		return nil, err
	}
	if err := attachResourceIdentities(ctx, r.db, items); err != nil {
		return nil, err
	}
	if err := r.attachProfileSummaries(ctx, items); err != nil {
		return nil, err
	}
	if err := r.attachHealthObservations(ctx, items); err != nil {
		return nil, err
	}
	if err := r.attachCollectorPresence(ctx, items); err != nil {
		return nil, err
	}
	if err := r.attachDatabaseOperationalSummaries(ctx, items); err != nil {
		return nil, err
	}
	out := make(map[uint64]*model.Resource, len(items))
	for i := range items {
		out[items[i].ID] = &items[i]
	}
	return out, nil
}

func (r *ResourceRepository) getResource(ctx context.Context, id uint64) (*model.Resource, error) {
	query := `select r.id, r.resource_type, r.resource_subtype, r.name, r.display_name,
	       r.environment_id, r.owner_id, r.lifecycle_status, r.health_status,
	       r.origin, r.labels, r.created_at, r.updated_at,
	       r.archived_at, r.archived_by, r.archive_reason,
	       (select rr.to_resource_id from resource_relations rr
	        where rr.from_resource_id = r.id and rr.relation_type = 'member_of'
	        limit 1) as cluster_id
	from resources r where r.id = ?`

	row := r.db.QueryRowContext(ctx, query, id)

	var (
		item          model.Resource
		rawLabels     string
		manualHealth  sql.NullString
		archivedAt    sql.NullTime
		archivedBy    sql.NullInt64
		archiveReason sql.NullString
		clusterId     sql.NullInt64
	)

	err := row.Scan(
		&item.ID,
		&item.ResourceType,
		&item.ResourceSubtype,
		&item.Name,
		&item.DisplayName,
		&item.EnvironmentID,
		&item.OwnerID,
		&item.LifecycleStatus,
		&manualHealth,
		&item.Origin,
		&rawLabels,
		&item.CreatedAt,
		&item.UpdatedAt,
		&archivedAt,
		&archivedBy,
		&archiveReason,
		&clusterId,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrResourceNotFound
		}
		return nil, err
	}

	if archivedAt.Valid {
		item.ArchivedAt = &archivedAt.Time
	}
	if archivedBy.Valid {
		v := uint64(archivedBy.Int64)
		item.ArchivedBy = &v
	}
	if archiveReason.Valid {
		item.ArchiveReason = &archiveReason.String
	}
	if clusterId.Valid {
		v := uint64(clusterId.Int64)
		item.ClusterId = &v
	}
	setManualHealthOverride(&item, manualHealth)

	if rawLabels == "" || rawLabels == "null" {
		item.Labels = map[string]string{}
	} else if err := json.Unmarshal([]byte(rawLabels), &item.Labels); err != nil {
		return nil, err
	}
	if err := loadResourceIdentity(ctx, r.db, &item); err != nil {
		return nil, err
	}

	item.ProfileSummary = r.buildProfileSummary(ctx, item.ID, item.ResourceType)
	items := []model.Resource{item}
	if err := r.attachHealthObservations(ctx, items); err != nil {
		return nil, err
	}
	item = items[0]

	if item.ResourceType == model.ResourceTypeDatabaseCluster {
		summary, err := r.buildDatabaseOperationalSummary(ctx, item.ID)
		if err != nil {
			return nil, err
		}
		item.DatabaseOperationalSummary = summary
	}

	return &item, nil
}

func (r *ResourceRepository) attachCollectorPresence(ctx context.Context, resources []model.Resource) error {
	if len(resources) == 0 {
		return nil
	}
	args := make([]any, len(resources))
	byID := make(map[uint64]int, len(resources))
	for i := range resources {
		args[i] = resources[i].ID
		byID[resources[i].ID] = i
	}
	args = append(args, maxCollectorStateEntries+1)
	rows, err := r.db.QueryContext(ctx, `select resource_id, machine_principal_id, name, missing_since from (
		select s.resource_id, s.machine_principal_id, coalesce(p.name, '') name, s.missing_since,
			row_number() over (partition by s.resource_id order by s.machine_principal_id) presence_rank
		from collector_ci_scan_states s
		left join machine_principals p on p.id = s.machine_principal_id
		where s.resource_id in (`+buildInClause(len(resources))+`)
	) ranked where presence_rank <= ? order by resource_id, machine_principal_id`, args...)
	if err != nil {
		return fmt.Errorf("load collector presence: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var resourceID uint64
		var presence model.CollectorPresence
		var missingSince sql.NullTime
		if err := rows.Scan(&resourceID, &presence.MachinePrincipalID, &presence.MachinePrincipalName, &missingSince); err != nil {
			return fmt.Errorf("scan collector presence: %w", err)
		}
		presence.Status = model.CollectorPresenceStatusPresent
		presence.Source = "collector"
		if missingSince.Valid {
			presence.Status = model.CollectorPresenceStatusMissing
			missing := missingSince.Time
			presence.MissingSince = &missing
		}
		if i, ok := byID[resourceID]; ok {
			if len(resources[i].CollectorPresence) == maxCollectorStateEntries {
				resources[i].CollectorPresenceTruncated = true
				continue
			}
			resources[i].CollectorPresence = append(resources[i].CollectorPresence, presence)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read collector presence: %w", err)
	}
	return nil
}

func (r *ResourceRepository) GetResourceProfile(id uint64) (*model.ResourceProfileResponse, error) {
	res, err := r.GetResource(id)
	if err != nil {
		return nil, err
	}

	profile, err := r.fetchProfile(res.ID, res.ResourceType)
	if err != nil {
		return nil, err
	}

	return &model.ResourceProfileResponse{
		ResourceID:      res.ID,
		ResourceType:    res.ResourceType,
		ResourceSubtype: res.ResourceSubtype,
		Profile:         profile,
	}, nil
}

// GetResourceProfiles loads typed profiles for a resource page in one query.
func (r *ResourceRepository) GetResourceProfiles(ctx context.Context, ids []uint64) (map[uint64]map[string]any, error) {
	profiles := make(map[uint64]map[string]any, len(ids))
	if len(ids) == 0 {
		return profiles, nil
	}

	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := r.db.QueryContext(ctx, `select r.id, case r.resource_type
		when 'database_instance' then case when dpi.resource_id is null then null else json_object('engine', dpi.engine, 'version', dpi.version, 'host', dpi.host, 'port', dpi.port, 'role', dpi.role) end
		when 'database_cluster' then case when dpc.resource_id is null then null else json_object('engine', dpc.engine, 'topologyMode', dpc.topology_mode, 'primaryEndpoint', dpc.primary_endpoint) end
		when 'service' then case when sp.resource_id is null then null else json_object('systemName', sp.system_name, 'repositoryUrl', sp.repository_url, 'runtimeEnv', sp.runtime_env) end
		when 'host' then case when hp.resource_id is null then null else json_object('hostname', hp.hostname, 'ipAddress', hp.ip_address, 'osName', hp.os_name) end
		when 'domain_name' then case when dnp.resource_id is null then null else json_object('fqdn', dnp.fqdn) end
		when 'database_proxy' then case when dpp.resource_id is null then null else json_object('technologySubtype', dpp.technology_subtype, 'host', dpp.host, 'port', dpp.port, 'role', dpp.role, 'version', dpp.version) end
		when 'virtual_ip' then case when vip.resource_id is null then null else json_object('ipAddress', vip.ip_address) end
		when 'control_plane_component' then case when cpp.resource_id is null then null else json_object('componentSubtype', cpp.component_subtype, 'endpoint', cpp.endpoint, 'version', cpp.version, 'role', cpp.role) end
		else json_object() end
		from resources r
		left join resource_profiles_database_instance dpi on dpi.resource_id = r.id
		left join resource_profiles_database_cluster dpc on dpc.resource_id = r.id
		left join resource_profiles_service sp on sp.resource_id = r.id
		left join resource_profiles_host hp on hp.resource_id = r.id
		left join resource_profiles_domain_name dnp on dnp.resource_id = r.id
		left join resource_profiles_database_proxy dpp on dpp.resource_id = r.id
		left join resource_profiles_virtual_ip vip on vip.resource_id = r.id
		left join resource_profiles_control_plane_component cpp on cpp.resource_id = r.id
		where r.id in (`+buildInClause(len(ids))+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("list resource profiles: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id uint64
		var rawProfile sql.NullString
		if err := rows.Scan(&id, &rawProfile); err != nil {
			return nil, fmt.Errorf("scan resource profile: %w", err)
		}
		profile := map[string]any{}
		if rawProfile.Valid && rawProfile.String != "" {
			if err := json.Unmarshal([]byte(rawProfile.String), &profile); err != nil {
				return nil, fmt.Errorf("decode resource profile: %w", err)
			}
		}
		profiles[id] = profile
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list resource profiles: %w", err)
	}
	return profiles, nil
}

func (r *ResourceRepository) fetchProfile(resourceID uint64, resourceType model.ResourceType) (map[string]any, error) {
	return fetchProfile(context.Background(), r.db, resourceID, resourceType)
}

type profileQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func fetchProfile(ctx context.Context, q profileQueryer, id uint64, resourceType model.ResourceType) (map[string]any, error) {
	var err error
	switch resourceType {
	case model.ResourceTypeDatabaseInstance:
		var engine, version, host, role string
		var port int
		err = q.QueryRowContext(ctx, `select engine, version, host, port, role from resource_profiles_database_instance where resource_id = ?`, id).Scan(&engine, &version, &host, &port, &role)
		if err == nil {
			return map[string]any{"engine": engine, "version": version, "host": host, "port": port, "role": role}, nil
		}
	case model.ResourceTypeDatabaseCluster:
		var engine, topologyMode, primaryEndpoint string
		err = q.QueryRowContext(ctx, `select engine, topology_mode, primary_endpoint from resource_profiles_database_cluster where resource_id = ?`, id).Scan(&engine, &topologyMode, &primaryEndpoint)
		if err == nil {
			return map[string]any{"engine": engine, "topologyMode": topologyMode, "primaryEndpoint": primaryEndpoint}, nil
		}
	case model.ResourceTypeService:
		var systemName, repositoryURL, runtimeEnv string
		err = q.QueryRowContext(ctx, `select system_name, repository_url, runtime_env from resource_profiles_service where resource_id = ?`, id).Scan(&systemName, &repositoryURL, &runtimeEnv)
		if err == nil {
			return map[string]any{"systemName": systemName, "repositoryUrl": repositoryURL, "runtimeEnv": runtimeEnv}, nil
		}
	case model.ResourceTypeHost:
		var hostname, ipAddress, osName string
		err = q.QueryRowContext(ctx, `select hostname, ip_address, os_name from resource_profiles_host where resource_id = ?`, id).Scan(&hostname, &ipAddress, &osName)
		if err == nil {
			return map[string]any{"hostname": hostname, "ipAddress": ipAddress, "osName": osName}, nil
		}
	case model.ResourceTypeDomainName:
		var fqdn string
		err = q.QueryRowContext(ctx, `select fqdn from resource_profiles_domain_name where resource_id = ?`, id).Scan(&fqdn)
		if err == nil {
			return map[string]any{"fqdn": fqdn}, nil
		}
	case model.ResourceTypeDatabaseProxy:
		var technologySubtype, host, role, version string
		var port int
		err = q.QueryRowContext(ctx, `select technology_subtype, host, port, role, version from resource_profiles_database_proxy where resource_id = ?`, id).Scan(&technologySubtype, &host, &port, &role, &version)
		if err == nil {
			return map[string]any{"technologySubtype": technologySubtype, "host": host, "port": port, "role": role, "version": version}, nil
		}
	case model.ResourceTypeVirtualIP:
		var ipAddress string
		err = q.QueryRowContext(ctx, `select ip_address from resource_profiles_virtual_ip where resource_id = ?`, id).Scan(&ipAddress)
		if err == nil {
			return map[string]any{"ipAddress": ipAddress}, nil
		}
	case model.ResourceTypeControlPlaneComponent:
		var componentSubtype, endpoint, version, role string
		err = q.QueryRowContext(ctx, `select component_subtype, endpoint, version, role from resource_profiles_control_plane_component where resource_id = ?`, id).Scan(&componentSubtype, &endpoint, &version, &role)
		if err == nil {
			return map[string]any{"componentSubtype": componentSubtype, "endpoint": endpoint, "version": version, "role": role}, nil
		}
	default:
		return map[string]any{}, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return map[string]any{}, nil
	}
	return nil, fmt.Errorf("fetch %s profile: %w", resourceType, err)
}

const (
	upsertHostProfileSQL = `INSERT INTO resource_profiles_host (resource_id, hostname, ip_address, os_name, spec)
		 VALUES (?, ?, ?, ?, '{}')
		 ON DUPLICATE KEY UPDATE hostname = VALUES(hostname), ip_address = VALUES(ip_address), os_name = VALUES(os_name)`

	upsertDatabaseInstanceProfileSQL = `INSERT INTO resource_profiles_database_instance (resource_id, engine, version, host, port, role, spec)
		 VALUES (?, ?, ?, ?, ?, ?, '{}')
		 ON DUPLICATE KEY UPDATE engine = VALUES(engine), version = VALUES(version), host = VALUES(host), port = VALUES(port), role = VALUES(role)`

	upsertDatabaseClusterProfileSQL = `INSERT INTO resource_profiles_database_cluster (resource_id, engine, topology_mode, primary_endpoint, spec)
		 VALUES (?, ?, ?, ?, '{}')
		 ON DUPLICATE KEY UPDATE engine = VALUES(engine), topology_mode = VALUES(topology_mode), primary_endpoint = VALUES(primary_endpoint)`

	upsertServiceProfileSQL = `INSERT INTO resource_profiles_service (resource_id, system_name, repository_url, runtime_env, spec)
		 VALUES (?, ?, ?, ?, '{}')
		 ON DUPLICATE KEY UPDATE system_name = VALUES(system_name), repository_url = VALUES(repository_url), runtime_env = VALUES(runtime_env)`

	upsertDomainNameProfileSQL = `INSERT INTO resource_profiles_domain_name (resource_id, fqdn, spec)
		 VALUES (?, ?, '{}')
		 ON DUPLICATE KEY UPDATE fqdn = VALUES(fqdn)`

	upsertVirtualIPProfileSQL = `INSERT INTO resource_profiles_virtual_ip (resource_id, ip_address, spec)
		 VALUES (?, ?, '{}')
		 ON DUPLICATE KEY UPDATE ip_address = VALUES(ip_address)`

	// patch statements merge submitted fields (COALESCE) and create the row
	// when absent; omitted fields keep their current values. Each pointer
	// argument appears twice: once for the INSERT branch, once for UPDATE.
	patchHostProfileSQL = `INSERT INTO resource_profiles_host (resource_id, hostname, ip_address, os_name, spec)
		 VALUES (?, COALESCE(?, ''), COALESCE(?, ''), COALESCE(?, ''), '{}')
		 ON DUPLICATE KEY UPDATE hostname = COALESCE(?, hostname), ip_address = COALESCE(?, ip_address), os_name = COALESCE(?, os_name)`

	patchDatabaseInstanceProfileSQL = `INSERT INTO resource_profiles_database_instance (resource_id, engine, version, host, port, role, spec)
		 VALUES (?, COALESCE(?, ''), COALESCE(?, ''), COALESCE(?, ''), COALESCE(?, 0), COALESCE(?, ''), '{}')
		 ON DUPLICATE KEY UPDATE engine = COALESCE(?, engine), version = COALESCE(?, version), host = COALESCE(?, host), port = COALESCE(?, port), role = COALESCE(?, role)`

	patchDatabaseClusterProfileSQL = `INSERT INTO resource_profiles_database_cluster (resource_id, engine, topology_mode, primary_endpoint, spec)
		 VALUES (?, COALESCE(?, ''), COALESCE(?, ''), COALESCE(?, ''), '{}')
		 ON DUPLICATE KEY UPDATE engine = COALESCE(?, engine), topology_mode = COALESCE(?, topology_mode), primary_endpoint = COALESCE(?, primary_endpoint)`

	patchServiceProfileSQL = `INSERT INTO resource_profiles_service (resource_id, system_name, repository_url, runtime_env, spec)
		 VALUES (?, COALESCE(?, ''), COALESCE(?, ''), COALESCE(?, ''), '{}')
		 ON DUPLICATE KEY UPDATE system_name = COALESCE(?, system_name), repository_url = COALESCE(?, repository_url), runtime_env = COALESCE(?, runtime_env)`

	patchDomainNameProfileSQL = `INSERT INTO resource_profiles_domain_name (resource_id, fqdn, spec)
		 VALUES (?, COALESCE(?, ''), '{}')
		 ON DUPLICATE KEY UPDATE fqdn = COALESCE(?, fqdn)`
	upsertDatabaseProxyProfileSQL = `INSERT INTO resource_profiles_database_proxy (resource_id, technology_subtype, host, port, role, version, spec)
		 VALUES (?, ?, ?, ?, ?, ?, '{}')
		 ON DUPLICATE KEY UPDATE technology_subtype = VALUES(technology_subtype), host = VALUES(host), port = VALUES(port), role = VALUES(role), version = VALUES(version)`

	patchVirtualIPProfileSQL = `INSERT INTO resource_profiles_virtual_ip (resource_id, ip_address, spec)
		 VALUES (?, COALESCE(?, ''), '{}')
		 ON DUPLICATE KEY UPDATE ip_address = COALESCE(?, ip_address)`
	upsertControlPlaneComponentProfileSQL = `INSERT INTO resource_profiles_control_plane_component (resource_id, component_subtype, endpoint, version, role, spec)
		 VALUES (?, ?, ?, ?, ?, '{}')
		 ON DUPLICATE KEY UPDATE component_subtype = VALUES(component_subtype), endpoint = VALUES(endpoint), version = VALUES(version), role = VALUES(role)`

	patchDatabaseProxyProfileSQL = `INSERT INTO resource_profiles_database_proxy (resource_id, technology_subtype, host, port, role, version, spec)
		 VALUES (?, COALESCE(?, ''), COALESCE(?, ''), COALESCE(?, 0), COALESCE(?, ''), COALESCE(?, ''), '{}')
		 ON DUPLICATE KEY UPDATE technology_subtype = COALESCE(?, technology_subtype), host = COALESCE(?, host), port = COALESCE(?, port), role = COALESCE(?, role), version = COALESCE(?, version)`

	patchControlPlaneComponentProfileSQL = `INSERT INTO resource_profiles_control_plane_component (resource_id, component_subtype, endpoint, version, role, spec)
		 VALUES (?, COALESCE(?, ''), COALESCE(?, ''), COALESCE(?, ''), COALESCE(?, ''), '{}')
		 ON DUPLICATE KEY UPDATE component_subtype = COALESCE(?, component_subtype), endpoint = COALESCE(?, endpoint), version = COALESCE(?, version), role = COALESCE(?, role)`
)

// upsertProfileTx writes the typed profile row inside the create-with-profile
// transaction. The per-type field dispatch mirrors ProfileService.writeProfile
// in internal/service/profile_service.go; keep the two mappings in sync.
func upsertProfileTx(ctx context.Context, tx *sql.Tx, resourceID uint64, resourceType model.ResourceType, fields map[string]any) error {
	switch resourceType {
	case model.ResourceTypeHost:
		_, err := tx.ExecContext(ctx, upsertHostProfileSQL, resourceID,
			profileFieldString(fields, "hostname"), profileFieldString(fields, "ipAddress"), profileFieldString(fields, "osName"))
		return err
	case model.ResourceTypeDatabaseInstance:
		_, err := tx.ExecContext(ctx, upsertDatabaseInstanceProfileSQL, resourceID,
			profileFieldString(fields, "engine"), profileFieldString(fields, "version"),
			profileFieldString(fields, "host"), profileFieldInt(fields, "port"), profileFieldString(fields, "role"))
		return err
	case model.ResourceTypeDatabaseCluster:
		_, err := tx.ExecContext(ctx, upsertDatabaseClusterProfileSQL, resourceID,
			profileFieldString(fields, "engine"), profileFieldString(fields, "topologyMode"), profileFieldString(fields, "primaryEndpoint"))
		return err
	case model.ResourceTypeService:
		_, err := tx.ExecContext(ctx, upsertServiceProfileSQL, resourceID,
			profileFieldString(fields, "systemName"), profileFieldString(fields, "repositoryUrl"), profileFieldString(fields, "runtimeEnv"))
		return err
	case model.ResourceTypeDomainName:
		_, err := tx.ExecContext(ctx, upsertDomainNameProfileSQL, resourceID, profileFieldString(fields, "fqdn"))
		return err
	case model.ResourceTypeDatabaseProxy:
		_, err := tx.ExecContext(ctx, upsertDatabaseProxyProfileSQL, resourceID,
			profileFieldString(fields, "technologySubtype"), profileFieldString(fields, "host"),
			profileFieldInt(fields, "port"), profileFieldString(fields, "role"), profileFieldString(fields, "version"))
		return err
	case model.ResourceTypeVirtualIP:
		_, err := tx.ExecContext(ctx, upsertVirtualIPProfileSQL, resourceID, profileFieldString(fields, "ipAddress"))
		return err
	case model.ResourceTypeControlPlaneComponent:
		_, err := tx.ExecContext(ctx, upsertControlPlaneComponentProfileSQL, resourceID,
			profileFieldString(fields, "componentSubtype"), profileFieldString(fields, "endpoint"),
			profileFieldString(fields, "version"), profileFieldString(fields, "role"))
		return err
	default:
		return service.ErrProfileNotSupported
	}
}

func profileFieldString(fields map[string]any, key string) string {
	v, ok := fields[key]
	if !ok {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return fmt.Sprintf("%v", v)
	}
	return s
}

func profileFieldInt(fields map[string]any, key string) int {
	v, ok := fields[key]
	if !ok {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		v, err := n.Int64()
		if err == nil {
			return int(v)
		}
		return 0
	default:
		return 0
	}
}

// profileFieldStringPtr returns nil when the key is absent (field omitted)
// and a pointer to the value otherwise, so a single COALESCE statement can
// distinguish "omit" from "set to empty".
func profileFieldStringPtr(fields map[string]any, key string) *string {
	if _, ok := fields[key]; !ok {
		return nil
	}
	s := profileFieldString(fields, key)
	return &s
}

// profileFieldIntPtr is the integer counterpart of profileFieldStringPtr.
func profileFieldIntPtr(fields map[string]any, key string) *int {
	if _, ok := fields[key]; !ok {
		return nil
	}
	n := profileFieldInt(fields, key)
	return &n
}

// PatchProfile merges the submitted profile fields in a single atomic
// statement: nil pointers leave the stored value unchanged, non-nil values
// are written (explicit empty/zero values honored), and the row is created
// when absent. The per-type field dispatch mirrors ProfileService.writeProfile
// in internal/service/profile_service.go; keep the two mappings in sync.
type sqlExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (r *ResourceRepository) PatchProfile(ctx context.Context, resourceID uint64, resourceType model.ResourceType, fields map[string]any) error {
	return patchProfile(ctx, r.db, resourceID, resourceType, fields)
}

func patchProfile(ctx context.Context, execer sqlExecer, resourceID uint64, resourceType model.ResourceType, fields map[string]any) error {
	switch resourceType {
	case model.ResourceTypeHost:
		hostname := profileFieldStringPtr(fields, "hostname")
		ipAddress := profileFieldStringPtr(fields, "ipAddress")
		osName := profileFieldStringPtr(fields, "osName")
		_, err := execer.ExecContext(ctx, patchHostProfileSQL, resourceID, hostname, ipAddress, osName, hostname, ipAddress, osName)
		return err
	case model.ResourceTypeDatabaseInstance:
		engine := profileFieldStringPtr(fields, "engine")
		version := profileFieldStringPtr(fields, "version")
		host := profileFieldStringPtr(fields, "host")
		port := profileFieldIntPtr(fields, "port")
		role := profileFieldStringPtr(fields, "role")
		_, err := execer.ExecContext(ctx, patchDatabaseInstanceProfileSQL, resourceID, engine, version, host, port, role, engine, version, host, port, role)
		return err
	case model.ResourceTypeDatabaseCluster:
		engine := profileFieldStringPtr(fields, "engine")
		topologyMode := profileFieldStringPtr(fields, "topologyMode")
		primaryEndpoint := profileFieldStringPtr(fields, "primaryEndpoint")
		_, err := execer.ExecContext(ctx, patchDatabaseClusterProfileSQL, resourceID, engine, topologyMode, primaryEndpoint, engine, topologyMode, primaryEndpoint)
		return err
	case model.ResourceTypeService:
		systemName := profileFieldStringPtr(fields, "systemName")
		repositoryUrl := profileFieldStringPtr(fields, "repositoryUrl")
		runtimeEnv := profileFieldStringPtr(fields, "runtimeEnv")
		_, err := execer.ExecContext(ctx, patchServiceProfileSQL, resourceID, systemName, repositoryUrl, runtimeEnv, systemName, repositoryUrl, runtimeEnv)
		return err
	case model.ResourceTypeDomainName:
		fqdn := profileFieldStringPtr(fields, "fqdn")
		_, err := execer.ExecContext(ctx, patchDomainNameProfileSQL, resourceID, fqdn, fqdn)
		return err
	case model.ResourceTypeDatabaseProxy:
		technologySubtype := profileFieldStringPtr(fields, "technologySubtype")
		host := profileFieldStringPtr(fields, "host")
		port := profileFieldIntPtr(fields, "port")
		role := profileFieldStringPtr(fields, "role")
		version := profileFieldStringPtr(fields, "version")
		_, err := execer.ExecContext(ctx, patchDatabaseProxyProfileSQL, resourceID, technologySubtype, host, port, role, version, technologySubtype, host, port, role, version)
		return err
	case model.ResourceTypeVirtualIP:
		ipAddress := profileFieldStringPtr(fields, "ipAddress")
		_, err := execer.ExecContext(ctx, patchVirtualIPProfileSQL, resourceID, ipAddress, ipAddress)
		return err
	case model.ResourceTypeControlPlaneComponent:
		componentSubtype := profileFieldStringPtr(fields, "componentSubtype")
		endpoint := profileFieldStringPtr(fields, "endpoint")
		version := profileFieldStringPtr(fields, "version")
		role := profileFieldStringPtr(fields, "role")
		_, err := execer.ExecContext(ctx, patchControlPlaneComponentProfileSQL, resourceID, componentSubtype, endpoint, version, role, componentSubtype, endpoint, version, role)
		return err
	default:
		return service.ErrProfileNotSupported
	}
}

func (r *ResourceRepository) UpsertHostProfile(ctx context.Context, resourceID uint64, hostname, ipAddress, osName string) error {
	_, err := r.db.ExecContext(ctx, upsertHostProfileSQL, resourceID, hostname, ipAddress, osName)
	return err
}

func (r *ResourceRepository) UpsertDatabaseInstanceProfile(ctx context.Context, resourceID uint64, engine, version, host string, port int, role string) error {
	_, err := r.db.ExecContext(ctx, upsertDatabaseInstanceProfileSQL, resourceID, engine, version, host, port, role)
	return err
}

func (r *ResourceRepository) UpsertDatabaseClusterProfile(ctx context.Context, resourceID uint64, engine, topologyMode, primaryEndpoint string) error {
	_, err := r.db.ExecContext(ctx, upsertDatabaseClusterProfileSQL, resourceID, engine, topologyMode, primaryEndpoint)
	return err
}

func (r *ResourceRepository) UpsertServiceProfile(ctx context.Context, resourceID uint64, systemName, repositoryUrl, runtimeEnv string) error {
	_, err := r.db.ExecContext(ctx, upsertServiceProfileSQL, resourceID, systemName, repositoryUrl, runtimeEnv)
	return err
}

func (r *ResourceRepository) UpsertDomainNameProfile(ctx context.Context, resourceID uint64, fqdn string) error {
	_, err := r.db.ExecContext(ctx, upsertDomainNameProfileSQL, resourceID, fqdn)
	return err
}

func (r *ResourceRepository) UpsertDatabaseProxyProfile(ctx context.Context, resourceID uint64, technologySubtype, host string, port int, role, version string) error {
	_, err := r.db.ExecContext(ctx, upsertDatabaseProxyProfileSQL, resourceID, technologySubtype, host, port, role, version)
	return err
}

func (r *ResourceRepository) UpsertVirtualIPProfile(ctx context.Context, resourceID uint64, ipAddress string) error {
	_, err := r.db.ExecContext(ctx, upsertVirtualIPProfileSQL, resourceID, ipAddress)
	return err
}

func (r *ResourceRepository) UpsertControlPlaneComponentProfile(ctx context.Context, resourceID uint64, componentSubtype, endpoint, version, role string) error {
	_, err := r.db.ExecContext(ctx, upsertControlPlaneComponentProfileSQL, resourceID, componentSubtype, endpoint, version, role)
	return err
}

func (r *ResourceRepository) DeleteProfile(ctx context.Context, resourceID uint64, resourceType string) error {
	return deleteProfile(ctx, r.db, resourceID, resourceType)
}

func deleteProfile(ctx context.Context, execer sqlExecer, resourceID uint64, resourceType string) error {
	tableMap := map[string]string{
		"host":                    "resource_profiles_host",
		"database_instance":       "resource_profiles_database_instance",
		"database_cluster":        "resource_profiles_database_cluster",
		"service":                 "resource_profiles_service",
		"domain_name":             "resource_profiles_domain_name",
		"virtual_ip":              "resource_profiles_virtual_ip",
		"database_proxy":          "resource_profiles_database_proxy",
		"control_plane_component": "resource_profiles_control_plane_component",
	}
	table, ok := tableMap[resourceType]
	if !ok {
		return nil
	}
	_, err := execer.ExecContext(ctx, "DELETE FROM "+table+" WHERE resource_id = ?", resourceID)
	return err
}

func (r *ResourceRepository) PutProfileWithAudit(ctx context.Context, resourceID uint64, resourceType model.ResourceType, fields map[string]any, actorUserID uint64, eventType string) error {
	return r.mutateProfileWithAudit(ctx, resourceID, resourceType, fields, actorUserID, eventType, "put")
}

func (r *ResourceRepository) PatchProfileWithAudit(ctx context.Context, resourceID uint64, resourceType model.ResourceType, fields map[string]any, actorUserID uint64, eventType string) error {
	return r.mutateProfileWithAudit(ctx, resourceID, resourceType, fields, actorUserID, eventType, "patch")
}

func (r *ResourceRepository) DeleteProfileWithAudit(ctx context.Context, resourceID uint64, resourceType model.ResourceType, actorUserID uint64, eventType string) error {
	return r.mutateProfileWithAudit(ctx, resourceID, resourceType, nil, actorUserID, eventType, "delete")
}

func (r *ResourceRepository) mutateProfileWithAudit(ctx context.Context, resourceID uint64, resourceType model.ResourceType, fields map[string]any, actorUserID uint64, eventType, mutation string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin inventory profile transaction: %w", err)
	}
	defer tx.Rollback()
	if _, err := getResourceForUpdate(ctx, tx, resourceID); err != nil {
		return err
	}
	before, err := fetchProfile(ctx, tx, resourceID, resourceType)
	if err != nil {
		return err
	}
	switch mutation {
	case "put":
		err = upsertProfileTx(ctx, tx, resourceID, resourceType, fields)
	case "patch":
		err = patchProfile(ctx, tx, resourceID, resourceType, fields)
	case "delete":
		err = deleteProfile(ctx, tx, resourceID, string(resourceType))
	default:
		return fmt.Errorf("unsupported profile mutation %q", mutation)
	}
	if err != nil {
		return fmt.Errorf("%s inventory profile: %w", mutation, err)
	}
	after, err := fetchProfile(ctx, tx, resourceID, resourceType)
	if err != nil {
		return err
	}
	if err := insertInventoryAuditTx(ctx, tx, actorUserID, resourceID, eventType, auditMapChanges("profile.", before, after)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit inventory profile transaction: %w", err)
	}
	return nil
}

// insertResourceSQL is shared by CreateResource and CreateResourceWithProfile
// so the single-transaction path and the standalone path write the same row.
const insertResourceSQL = `insert into resources
	(resource_type, resource_subtype, name, display_name,
	 environment_id, owner_id, lifecycle_status, health_status,
	 origin, labels, created_at, updated_at)
	values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NOW(), NOW())`

func (r *ResourceRepository) CreateResource(ctx context.Context, input model.ResourceCreateInput) (*model.Resource, error) {
	return r.createResource(ctx, input, nil, 0, "")
}

// CreateResourceWithProfile inserts the resource and its initial typed profile
// in a single transaction: if the profile write fails, the resource insert is
// rolled back, so a client can never receive success for a resource whose
// submitted profile was not persisted. The field dispatch mirrors
// ProfileService.writeProfile in internal/service/profile_service.go; keep the
// two mappings in sync when profile fields change.
func (r *ResourceRepository) CreateResourceWithProfile(ctx context.Context, input model.ResourceCreateInput, profile map[string]any) (*model.Resource, error) {
	return r.createResource(ctx, input, profile, 0, "")
}

func (r *ResourceRepository) CreateResourceWithAudit(ctx context.Context, input model.ResourceCreateInput, profile map[string]any, actorUserID uint64, eventType string) (*model.Resource, error) {
	if actorUserID == 0 || eventType == "" {
		return nil, errors.New("inventory audit actor and event type are required")
	}
	return r.createResource(ctx, input, profile, actorUserID, eventType)
}

func (r *ResourceRepository) createResource(ctx context.Context, input model.ResourceCreateInput, profile map[string]any, actorUserID uint64, eventType string) (*model.Resource, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin create resource transaction: %w", err)
	}
	defer tx.Rollback() // safe no-op after commit

	resourceID, err := createResourceTx(ctx, tx, input, profile)
	if err != nil {
		return nil, err
	}
	if actorUserID != 0 && eventType != "" {
		changes := []model.AuditChange{
			{Field: "name", Operation: model.AuditChangeAdd, After: input.Name},
			{Field: "resourceType", Operation: model.AuditChangeAdd, After: string(input.ResourceType)},
			{Field: "environmentId", Operation: model.AuditChangeAdd, After: input.EnvironmentID},
			{Field: "ownerId", Operation: model.AuditChangeAdd, After: input.OwnerID},
		}
		if err := insertInventoryAuditTx(ctx, tx, actorUserID, resourceID, eventType, changes); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit create resource transaction: %w", err)
	}

	return r.GetResourceContext(ctx, resourceID)
}

func createResourceTx(ctx context.Context, tx *sql.Tx, input model.ResourceCreateInput, profile map[string]any) (uint64, error) {
	input.ApplyLegacyCreateFields()
	labelsJSON, err := json.Marshal(input.Labels)
	if err != nil {
		return 0, fmt.Errorf("marshal labels: %w", err)
	}

	result, err := tx.ExecContext(ctx, insertResourceSQL,
		input.ResourceType, input.ResourceSubtype,
		input.Name, input.DisplayName,
		input.EnvironmentID, input.OwnerID,
		string(input.LifecycleStatus), string(input.HealthStatus),
		input.Origin,
		string(labelsJSON),
	)
	if err != nil {
		if conflict := classifyResourceConflict(err); conflict != nil {
			return 0, conflict
		}
		return 0, fmt.Errorf("insert resource: %w", err)
	}

	insertID, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("resource last insert id: %w", err)
	}

	resourceID := uint64(insertID)
	if err := insertResourceIdentityTx(ctx, tx, resourceID, input.EnvironmentID, input.Aliases, input.ExternalIdentifiers); err != nil {
		return 0, err
	}
	if profile != nil {
		if err := upsertProfileTx(ctx, tx, resourceID, input.ResourceType, profile); err != nil {
			return 0, fmt.Errorf("upsert profile for resource %d: %w", insertID, err)
		}
	}

	return resourceID, nil
}

func (r *ResourceRepository) PreviewIngestion(ctx context.Context, rows []service.IngestionRow) (*service.IngestionPreview, error) {
	if err := service.ValidateIngestionRows(rows); err != nil {
		return nil, err
	}
	ids, err := findIngestionCandidateIDs(ctx, r.db, rows)
	if err != nil {
		return nil, err
	}
	snapshots, err := loadIngestionSnapshots(ctx, r.db, sortedIDSet(ids), false)
	if err != nil {
		return nil, err
	}
	preview := service.PreviewIngestion(rows, snapshots)
	return &preview, nil
}

func (r *ResourceRepository) ConfirmIngestion(ctx context.Context, rows []service.IngestionRow, reviewedFingerprint string, actorUserID uint64) (*service.IngestionPreview, error) {
	if actorUserID == 0 {
		return nil, errors.New("inventory audit actor is required")
	}
	if strings.TrimSpace(reviewedFingerprint) == "" {
		return nil, fmt.Errorf("%w: reviewed fingerprint is required", service.ErrValidationFailed)
	}
	if err := service.ValidateIngestionRows(rows); err != nil {
		return nil, err
	}
	return r.confirmIngestion(ctx, rows, reviewedFingerprint, actorUserID, 0, nil)
}

func (r *ResourceRepository) ConfirmCollectorIngestion(ctx context.Context, principalID uint64, rows []service.IngestionRow, reviewedFingerprint string, metadata service.CollectorIngestionMetadata) (*service.IngestionPreview, error) {
	if principalID == 0 {
		return nil, errors.New("collector principal is required")
	}
	if strings.TrimSpace(reviewedFingerprint) == "" {
		return nil, fmt.Errorf("%w: reviewed fingerprint is required", service.ErrValidationFailed)
	}
	if err := service.ValidateCollectorIngestionMetadata(metadata); err != nil {
		return nil, err
	}
	if err := service.ValidateCollectorIngestionRows(rows); err != nil {
		return nil, err
	}
	payloadHash, err := collectorIngestionPayloadHash(rows, reviewedFingerprint)
	if err != nil {
		return nil, err
	}
	entry := &model.CollectorScanLedgerEntry{
		MachinePrincipalID: principalID,
		CollectorScanID:    metadata.ScanID,
		PayloadHash:        payloadHash,
		Result:             metadata.ScanResult,
		CompletedAt:        time.Now().UTC(),
	}
	return r.confirmIngestion(ctx, rows, reviewedFingerprint, 0, principalID, entry)
}

func collectorIngestionPayloadHash(rows []service.IngestionRow, reviewedFingerprint string) ([32]byte, error) {
	payload, err := json.Marshal(rows)
	if err != nil {
		return [32]byte{}, fmt.Errorf("marshal collector ingestion rows: %w", err)
	}
	input := make([]byte, 0, len(reviewedFingerprint)+1+len(payload))
	input = append(input, reviewedFingerprint...)
	input = append(input, 0)
	input = append(input, payload...)
	return sha256.Sum256(input), nil
}

func (r *ResourceRepository) confirmIngestion(ctx context.Context, rows []service.IngestionRow, reviewedFingerprint string, actorUserID, actorMachinePrincipalID uint64, collectorEntry *model.CollectorScanLedgerEntry) (*service.IngestionPreview, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin ingestion confirmation transaction: %w", err)
	}
	defer tx.Rollback()
	ids, err := findIngestionCandidateIDs(ctx, tx, rows)
	if err != nil {
		return nil, err
	}
	candidateIDs := sortedIDSet(ids)
	if collectorEntry != nil {
		if _, claimed, err := ClaimCollectorScan(ctx, tx, *collectorEntry); err != nil {
			return nil, mapCollectorScanError(err)
		} else if !claimed {
			snapshots, err := loadIngestionSnapshots(ctx, tx, candidateIDs, false)
			if err != nil {
				return nil, err
			}
			preview := service.PreviewIngestion(rows, snapshots)
			preview.Fingerprint = reviewedFingerprint
			return &preview, nil
		}
	}

	lockIDs := append([]uint64(nil), candidateIDs...)
	for _, row := range rows {
		for _, relation := range row.Relations {
			lockIDs = append(lockIDs, relation.TargetID)
		}
	}
	if err := lockResourceRows(ctx, tx, lockIDs...); err != nil {
		return nil, err
	}
	snapshots, err := loadIngestionSnapshots(ctx, tx, candidateIDs, false)
	if err != nil {
		return nil, err
	}
	preview := service.PreviewIngestion(rows, snapshots)
	if !preview.Confirmable {
		return &preview, service.ErrIngestionConflict
	}
	if preview.Fingerprint != reviewedFingerprint {
		return &preview, service.ErrIngestionFingerprintMismatch
	}

	auditChanges := map[uint64][]model.AuditChange{}
	seenResourceIDs := make([]uint64, 0, len(rows))
	for i, row := range rows {
		previewRow := preview.Rows[i]
		resourceID := previewRow.MatchedID
		if previewRow.Action == service.PreviewCreate {
			input := ingestionCreateInput(row, actorUserID)
			if collectorEntry != nil {
				input = collectorIngestionCreateInput(row)
			}
			resourceID, err = createResourceTx(ctx, tx, input, row.Profile)
			if err != nil {
				return &preview, err
			}
			preview.Rows[i].MatchedID = resourceID
		} else if hasResourceFieldChanges(previewRow.Diff) {
			if err := applyIngestionResourceUpdate(ctx, tx, resourceID, row, previewRow.Diff); err != nil {
				return &preview, err
			}
		}
		if err := applyIngestionProfile(ctx, tx, resourceID, row, previewRow.Diff); err != nil {
			return &preview, err
		}
		if err := applyIngestionObserved(ctx, tx, resourceID, row, previewRow.Diff); err != nil {
			return &preview, err
		}
		auditChanges[resourceID] = append(auditChanges[resourceID], sourceIngestionAuditChanges(previewRow.Action, previewRow.Diff)...)
		if err := applyIngestionRelations(ctx, tx, actorUserID, resourceID, row, previewRow.Diff, auditChanges); err != nil {
			return &preview, err
		}
		seenResourceIDs = append(seenResourceIDs, resourceID)
	}
	if collectorEntry == nil {
		if err := insertIngestionAudits(ctx, tx, actorUserID, auditChanges); err != nil {
			return &preview, err
		}
	} else {
		if err := insertCollectorIngestionAudits(ctx, tx, actorMachinePrincipalID, auditChanges); err != nil {
			return &preview, err
		}
		if err := ApplyCollectorScanStates(ctx, tx, *collectorEntry, seenResourceIDs); err != nil {
			return &preview, mapCollectorScanError(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return &preview, fmt.Errorf("commit ingestion confirmation transaction: %w", err)
	}
	return &preview, nil
}

func mapCollectorScanError(err error) error {
	var conflict *CollectorScanConflictError
	if errors.As(err, &conflict) {
		return fmt.Errorf("%w: %v", service.ErrCollectorScanConflict, conflict)
	}
	var limit *CollectorStateLimitError
	if errors.As(err, &limit) {
		return fmt.Errorf("%w: %v", service.ErrCollectorStateLimit, limit)
	}
	return err
}

func collectorIngestionCreateInput(row service.IngestionRow) model.ResourceCreateInput {
	return model.ResourceCreateInput{
		ResourceType:        row.CIType,
		Name:                row.Name,
		DisplayName:         row.DisplayName,
		EnvironmentID:       row.EnvironmentID,
		LifecycleStatus:     model.LifecycleStatusRunning,
		HealthStatus:        model.HealthStatusUnknown,
		Origin:              model.ResourceOriginDiscovered,
		Source:              string(model.ResourceOriginDiscovered),
		Aliases:             row.Aliases,
		ExternalIdentifiers: row.ExternalIdentifiers,
		Labels:              map[string]string{},
	}
}

func ingestionCreateInput(row service.IngestionRow, actorUserID uint64) model.ResourceCreateInput {
	return model.ResourceCreateInput{
		ResourceType:        row.CIType,
		Name:                row.Name,
		DisplayName:         row.DisplayName,
		EnvironmentID:       row.EnvironmentID,
		OwnerID:             actorUserID,
		LifecycleStatus:     model.LifecycleStatusRunning,
		HealthStatus:        model.HealthStatusUnknown,
		Origin:              model.ResourceOriginImported,
		Source:              string(model.ResourceOriginImported),
		Aliases:             row.Aliases,
		ExternalIdentifiers: row.ExternalIdentifiers,
		Labels:              map[string]string{},
	}
}

func hasResourceFieldChanges(diff service.IngestionDiff) bool {
	for field := range diff.Fields {
		if field == "ciType" {
			return true
		}
		if field == "environmentId" || field == "name" || field == "displayName" || field == "aliases" || field == "externalIdentifiers" {
			return true
		}
	}
	return false
}

func applyIngestionResourceUpdate(ctx context.Context, tx *sql.Tx, resourceID uint64, row service.IngestionRow, diff service.IngestionDiff) error {
	if _, ok := diff.Fields["ciType"]; ok {
		return fmt.Errorf("%w: ciType cannot be changed by ingestion", service.ErrValidationFailed)
	}
	input := model.ResourceUpdateInput{}
	if _, ok := diff.Fields["environmentId"]; ok {
		input.EnvironmentID = &row.EnvironmentID
	}
	if _, ok := diff.Fields["name"]; ok {
		input.Name = &row.Name
	}
	if _, ok := diff.Fields["displayName"]; ok {
		input.DisplayName = &row.DisplayName
	}
	if _, ok := diff.Fields["aliases"]; ok {
		aliases := append([]string(nil), row.Aliases...)
		input.Aliases = &aliases
	}
	if _, ok := diff.Fields["externalIdentifiers"]; ok {
		identifiers := append([]model.ResourceExternalIdentifier(nil), row.ExternalIdentifiers...)
		input.ExternalIdentifiers = &identifiers
	}
	_, err := updateResourceTx(ctx, tx, resourceID, input)
	return err
}

func applyIngestionProfile(ctx context.Context, tx *sql.Tx, resourceID uint64, row service.IngestionRow, diff service.IngestionDiff) error {
	if len(diff.Profile) == 0 {
		return nil
	}
	if row.Profile == nil {
		return deleteProfile(ctx, tx, resourceID, string(row.CIType))
	}
	return upsertProfileTx(ctx, tx, resourceID, row.CIType, row.Profile)
}

func applyIngestionObserved(ctx context.Context, tx *sql.Tx, resourceID uint64, row service.IngestionRow, diff service.IngestionDiff) error {
	fields := make([]string, 0, len(diff.Observed))
	for field := range diff.Observed {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	for _, field := range fields {
		observed := row.ObservedValues[field]
		if err := putObservedValueTx(ctx, tx, resourceID, field, observed); err != nil {
			return err
		}
	}
	return nil
}

func putObservedValueTx(ctx context.Context, tx *sql.Tx, resourceID uint64, field string, observed service.ObservedValueInput) error {
	if err := validateEffectiveValueField(field); err != nil {
		return err
	}
	source := strings.TrimSpace(observed.Source)
	if source == "" {
		return fmt.Errorf("%w: observation source is required", service.ErrValidationFailed)
	}
	raw, err := json.Marshal(observed.Value)
	if err != nil {
		return fmt.Errorf("marshal observed %s: %w", field, err)
	}
	_, err = tx.ExecContext(ctx, `insert into resource_observed_values
		(resource_id, source, field_name, field_value, observed_at) values (?, ?, ?, ?, now(6))
		on duplicate key update field_value = values(field_value), observed_at = values(observed_at)`,
		resourceID, source, field, raw)
	if err != nil {
		return fmt.Errorf("write observed %s: %w", field, err)
	}
	return nil
}

func applyIngestionRelations(ctx context.Context, tx *sql.Tx, actorUserID, resourceID uint64, row service.IngestionRow, diff service.IngestionDiff, auditChanges map[uint64][]model.AuditChange) error {
	from, err := getResourceForUpdate(ctx, tx, resourceID)
	if err != nil {
		return err
	}
	for _, relation := range diff.Relations.Removed {
		if err := deleteRelationByTripleTx(ctx, tx, resourceID, relation.TargetID, relation.Type); err != nil {
			return err
		}
		addRelationAuditChanges(auditChanges, resourceID, relation.TargetID, relation.Type, model.AuditChangeRemove)
	}
	for _, relation := range diff.Relations.Added {
		to, err := getResourceForUpdate(ctx, tx, relation.TargetID)
		if err != nil {
			return err
		}
		if from.IsArchived() || to.IsArchived() {
			return service.ErrResourceArchived
		}
		if err := service.ValidateIngestionRelationship(*from, *to, relation.Type); err != nil {
			return err
		}
		if _, err := insertRelation(ctx, tx, model.RelationCreateInput{FromResourceID: resourceID, ToResourceID: relation.TargetID, RelationType: relation.Type}); err != nil {
			return err
		}
		addRelationAuditChanges(auditChanges, resourceID, relation.TargetID, relation.Type, model.AuditChangeAdd)
	}
	_ = actorUserID
	return nil
}

func deleteRelationByTripleTx(ctx context.Context, tx *sql.Tx, fromID, toID uint64, relationType model.RelationType) error {
	result, err := tx.ExecContext(ctx, `delete from resource_relations where from_resource_id = ? and to_resource_id = ? and relation_type = ?`, fromID, toID, relationType)
	if err != nil {
		return fmt.Errorf("delete relation: %w", err)
	}
	affected, _ := result.RowsAffected()
	if affected == 0 {
		return service.ErrRelationNotFound
	}
	return nil
}

func sourceIngestionAuditChanges(action service.PreviewAction, diff service.IngestionDiff) []model.AuditChange {
	changes := make([]model.AuditChange, 0, len(diff.Fields)+len(diff.Profile)+len(diff.Observed))
	addMapChanges := func(prefix string, values map[string]service.ValueDiff) {
		keys := make([]string, 0, len(values))
		for key := range values {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			changes = append(changes, ingestionAuditChange(prefix+ingestionAuditField(key), action, values[key]))
		}
	}
	addMapChanges("", diff.Fields)
	addMapChanges("profile.", diff.Profile)
	addMapChanges("observed.", diff.Observed)
	return changes
}

func ingestionAuditField(field string) string {
	switch field {
	case "ciType":
		return "identity.resourceType"
	case "name":
		return "identity.name"
	case "displayName":
		return "identity.displayName"
	case "aliases":
		return "identity.aliases"
	case "externalIdentifiers":
		return "identity.externalIdentifiers"
	default:
		return field
	}
}

func ingestionAuditChange(field string, action service.PreviewAction, diff service.ValueDiff) model.AuditChange {
	change := model.AuditChange{Field: field, Operation: model.AuditChangeUpdate, Before: diff.Before, After: diff.After}
	if action == service.PreviewCreate {
		change.Operation = model.AuditChangeAdd
		change.Before = nil
		return change
	}
	if diff.Before == nil {
		change.Operation = model.AuditChangeAdd
	} else if diff.After == nil {
		change.Operation = model.AuditChangeRemove
	}
	return change
}

func addRelationAuditChanges(changes map[uint64][]model.AuditChange, fromID, toID uint64, relationType model.RelationType, op model.AuditChangeOperation) {
	changes[fromID] = append(changes[fromID], relationAuditChange(relationType, op, toID, "outgoing"))
	changes[toID] = append(changes[toID], relationAuditChange(relationType, op, fromID, "incoming"))
}

func relationAuditChange(relationType model.RelationType, op model.AuditChangeOperation, relatedID uint64, direction string) model.AuditChange {
	change := model.AuditChange{
		Field:     "relationships." + string(relationType),
		Operation: op,
	}
	value := map[string]any{"relatedResourceId": relatedID, "direction": direction}
	if op == model.AuditChangeRemove {
		change.Before = value
	} else {
		change.After = value
	}
	return change
}

func insertIngestionAudits(ctx context.Context, tx *sql.Tx, actorUserID uint64, changesByResource map[uint64][]model.AuditChange) error {
	ids := sortedAuditIDs(changesByResource)
	for _, id := range ids {
		changes := changesByResource[id]
		if len(changes) == 0 {
			continue
		}
		if err := insertInventoryAuditTx(ctx, tx, actorUserID, id, "inventory.ingestion.confirmed", changes); err != nil {
			return err
		}
	}
	return nil
}

func insertCollectorIngestionAudits(ctx context.Context, tx *sql.Tx, actorMachinePrincipalID uint64, changesByResource map[uint64][]model.AuditChange) error {
	for _, id := range sortedAuditIDs(changesByResource) {
		changes := changesByResource[id]
		if len(changes) == 0 {
			continue
		}
		changesJSON, err := json.Marshal(changes)
		if err != nil {
			return fmt.Errorf("marshal inventory audit changes: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `insert into audit_events
			(actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result, changes)
			values (NULL, ?, ?, 'inventory.ingestion.confirmed', 'success', ?)`, actorMachinePrincipalID, id, changesJSON); err != nil {
			return fmt.Errorf("insert inventory audit event: %w", err)
		}
	}
	return nil
}

func sortedAuditIDs(changesByResource map[uint64][]model.AuditChange) []uint64 {
	ids := make([]uint64, 0, len(changesByResource))
	for id, changes := range changesByResource {
		if len(changes) > 0 {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

type ingestionSnapshotQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func findIngestionCandidateIDs(ctx context.Context, q ingestionSnapshotQueryer, rows []service.IngestionRow) (map[uint64]bool, error) {
	ids := map[uint64]bool{}
	for _, row := range rows {
		if err := addIngestionCandidateIDs(ctx, q, ids, `select id from resources where environment_id = ? and resource_type = ? and name = ?`, row.EnvironmentID, row.CIType, row.Name); err != nil {
			return nil, err
		}
		for _, alias := range row.Aliases {
			alias = strings.ToLower(strings.TrimSpace(alias))
			if alias == "" {
				continue
			}
			if err := addIngestionCandidateIDs(ctx, q, ids, `select resource_id from resource_aliases where environment_id = ? and alias = ?`, row.EnvironmentID, alias); err != nil {
				return nil, err
			}
		}
		for _, identifier := range row.ExternalIdentifiers {
			system := strings.ToLower(strings.TrimSpace(identifier.System))
			value := strings.TrimSpace(identifier.Value)
			if system == "" || value == "" {
				continue
			}
			if err := addIngestionCandidateIDs(ctx, q, ids, `select resource_id from resource_external_identifiers where external_system = ? and external_value = ?`, system, value); err != nil {
				return nil, err
			}
		}
	}
	return ids, nil
}

func addIngestionCandidateIDs(ctx context.Context, q ingestionSnapshotQueryer, ids map[uint64]bool, query string, args ...any) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids[id] = true
	}
	return rows.Err()
}

func sortedIDSet(ids map[uint64]bool) []uint64 {
	out := make([]uint64, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func loadIngestionSnapshots(ctx context.Context, q ingestionSnapshotQueryer, ids []uint64, forUpdate bool) ([]service.IngestionSnapshot, error) {
	snapshots := make([]service.IngestionSnapshot, 0, len(ids))
	for _, id := range ids {
		snapshot, err := loadIngestionSnapshot(ctx, q, id, forUpdate)
		if err != nil {
			return nil, err
		}
		snapshots = append(snapshots, snapshot)
	}
	return snapshots, nil
}

func loadIngestionSnapshot(ctx context.Context, q ingestionSnapshotQueryer, id uint64, forUpdate bool) (service.IngestionSnapshot, error) {
	query := "select " + resourceColumns + " from resources where id = ?"
	if forUpdate {
		query += " for update"
	}
	resource, err := scanResource(q.QueryRowContext(ctx, query, id))
	if errors.Is(err, sql.ErrNoRows) {
		return service.IngestionSnapshot{}, service.ErrResourceNotFound
	}
	if err != nil {
		return service.IngestionSnapshot{}, err
	}
	if err := loadResourceIdentity(ctx, q, &resource); err != nil {
		return service.IngestionSnapshot{}, err
	}
	profile, err := fetchProfile(ctx, q, resource.ID, resource.ResourceType)
	if err != nil {
		return service.IngestionSnapshot{}, err
	}
	observed, err := loadLatestObservedValues(ctx, q, resource.ID)
	if err != nil {
		return service.IngestionSnapshot{}, err
	}
	relations, err := loadOutgoingIngestionRelations(ctx, q, resource.ID)
	if err != nil {
		return service.IngestionSnapshot{}, err
	}
	return service.IngestionSnapshot{
		ID:                  resource.ID,
		EnvironmentID:       resource.EnvironmentID,
		CIType:              resource.ResourceType,
		Name:                resource.Name,
		DisplayName:         resource.DisplayName,
		Aliases:             resource.Aliases,
		ExternalIdentifiers: resource.ExternalIdentifiers,
		Profile:             profile,
		ObservedValues:      observed,
		Relations:           relations,
	}, nil
}

func loadLatestObservedValues(ctx context.Context, q ingestionSnapshotQueryer, resourceID uint64) (map[string]service.ObservedValueInput, error) {
	rows, err := q.QueryContext(ctx, `select field_name, source, field_value from (
		select field_name, source, field_value,
			row_number() over (partition by field_name order by observed_at desc, source desc) priority
		from resource_observed_values where resource_id = ?
	) observed where priority = 1 order by field_name`, resourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := map[string]service.ObservedValueInput{}
	for rows.Next() {
		var field, source, raw string
		if err := rows.Scan(&field, &source, &raw); err != nil {
			return nil, err
		}
		var value any
		if err := json.Unmarshal([]byte(raw), &value); err != nil {
			return nil, err
		}
		values[field] = service.ObservedValueInput{Source: source, Value: value}
	}
	return values, rows.Err()
}

func loadOutgoingIngestionRelations(ctx context.Context, q ingestionSnapshotQueryer, resourceID uint64) ([]service.IngestionRelation, error) {
	rows, err := q.QueryContext(ctx, `select relation_type, to_resource_id from resource_relations where from_resource_id = ? order by relation_type, to_resource_id`, resourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var relations []service.IngestionRelation
	for rows.Next() {
		var relation service.IngestionRelation
		if err := rows.Scan(&relation.Type, &relation.TargetID); err != nil {
			return nil, err
		}
		relations = append(relations, relation)
	}
	return relations, rows.Err()
}

func (r *ResourceRepository) UpdateResource(ctx context.Context, id uint64, input model.ResourceUpdateInput) (*model.Resource, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin resource update transaction: %w", err)
	}
	defer tx.Rollback()

	if _, err := updateResourceTx(ctx, tx, id, input); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit resource update transaction: %w", err)
	}
	return r.GetResource(id)
}

// UpdateResourceWithAudit locks the current CI, derives a server-owned field
// diff, and commits the resource update and audit evidence together.
func (r *ResourceRepository) UpdateResourceWithAudit(ctx context.Context, id uint64, input model.ResourceUpdateInput, actorUserID uint64, eventType string) (*model.Resource, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin inventory update transaction: %w", err)
	}
	defer tx.Rollback()

	existing, err := updateResourceTx(ctx, tx, id, input)
	if err != nil {
		return nil, err
	}

	if err := insertInventoryAuditTx(ctx, tx, actorUserID, id, eventType, resourceAuditChanges(*existing, input)); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit inventory update transaction: %w", err)
	}
	return r.GetResource(id)
}

func updateResourceTx(ctx context.Context, tx *sql.Tx, id uint64, input model.ResourceUpdateInput) (*model.Resource, error) {
	existing, err := getResourceForUpdate(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	query, args := resourceUpdateStatement(id, input)
	if query != "" {
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			if conflict := classifyResourceConflict(err); conflict != nil {
				return nil, conflict
			}
			return nil, fmt.Errorf("update resource %d: %w", id, err)
		}
	}
	environmentID := existing.EnvironmentID
	if input.EnvironmentID != nil {
		environmentID = *input.EnvironmentID
	}
	if err := replaceResourceIdentityTx(ctx, tx, id, environmentID, input); err != nil {
		return nil, err
	}
	return existing, nil
}

// UpsertHealthObservation stores only the newest evidence from an observer.
// Observation writes are operational evidence and intentionally emit no
// inventory audit event.
func (r *ResourceRepository) UpsertHealthObservation(ctx context.Context, resourceID uint64, observation model.HealthObservation) error {
	if resourceID == 0 {
		return errors.New("resource id is required")
	}
	if err := observation.Status.Validate(); err != nil {
		return fmt.Errorf("health status: %w", err)
	}
	observation.Observer = strings.TrimSpace(observation.Observer)
	if observation.Observer == "" || len(observation.Observer) > 191 {
		return errors.New("observer must be between 1 and 191 characters")
	}
	if observation.ObservedAt.IsZero() {
		return errors.New("observedAt is required")
	}
	_, err := r.db.ExecContext(ctx, `insert into resource_health_observations
		(resource_id, observer, health_status, observed_at) values (?, ?, ?, ?)
		on duplicate key update
		  health_status = if(values(observed_at) >= observed_at, values(health_status), health_status),
		  observed_at = greatest(observed_at, values(observed_at))`,
		resourceID, observation.Observer, observation.Status, observation.ObservedAt.UTC())
	if err != nil {
		return fmt.Errorf("upsert health observation: %w", err)
	}
	return nil
}

func getResourceForUpdate(ctx context.Context, tx *sql.Tx, id uint64) (*model.Resource, error) {
	item, err := scanResource(tx.QueryRowContext(ctx, "select "+resourceColumns+" from resources where id = ? for update", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, service.ErrResourceNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lock resource %d: %w", id, err)
	}
	if err := loadResourceIdentity(ctx, tx, &item); err != nil {
		return nil, err
	}
	return &item, nil
}

func lockResourceRows(ctx context.Context, tx *sql.Tx, ids ...uint64) error {
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var last uint64
	for _, id := range ids {
		if id == last {
			continue
		}
		var locked uint64
		if err := tx.QueryRowContext(ctx, `select id from resources where id = ? for update`, id).Scan(&locked); errors.Is(err, sql.ErrNoRows) {
			return service.ErrResourceNotFound
		} else if err != nil {
			return fmt.Errorf("lock resource %d: %w", id, err)
		}
		last = id
	}
	return nil
}

type resourceIdentityQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func loadResourceIdentity(ctx context.Context, q resourceIdentityQueryer, item *model.Resource) error {
	aliasRows, err := q.QueryContext(ctx, `select alias from resource_aliases where resource_id = ? order by alias`, item.ID)
	if err != nil {
		return fmt.Errorf("list aliases for resource %d: %w", item.ID, err)
	}
	defer aliasRows.Close()
	item.Aliases = []string{}
	for aliasRows.Next() {
		var alias string
		if err := aliasRows.Scan(&alias); err != nil {
			return err
		}
		item.Aliases = append(item.Aliases, alias)
	}
	if err := aliasRows.Err(); err != nil {
		return err
	}
	aliasRows.Close()

	identifierRows, err := q.QueryContext(ctx, `select external_system, external_value from resource_external_identifiers where resource_id = ? order by external_system, external_value`, item.ID)
	if err != nil {
		return fmt.Errorf("list external identifiers for resource %d: %w", item.ID, err)
	}
	defer identifierRows.Close()
	item.ExternalIdentifiers = []model.ResourceExternalIdentifier{}
	for identifierRows.Next() {
		var identifier model.ResourceExternalIdentifier
		if err := identifierRows.Scan(&identifier.System, &identifier.Value); err != nil {
			return err
		}
		item.ExternalIdentifiers = append(item.ExternalIdentifiers, identifier)
		if identifier.System == "legacy" {
			item.ExternalID = identifier.Value
		}
	}
	if err := identifierRows.Err(); err != nil {
		return err
	}
	item.Source = string(item.Origin)
	return nil
}

func scanListedResources(rows *sql.Rows) ([]model.Resource, error) {
	items := make([]model.Resource, 0)
	for rows.Next() {
		item, err := scanListedResource(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func scanListedResource(rows *sql.Rows) (model.Resource, error) {
	var (
		item          model.Resource
		rawLabels     string
		manualHealth  sql.NullString
		archivedAt    sql.NullTime
		archivedBy    sql.NullInt64
		archiveReason sql.NullString
		clusterId     sql.NullInt64
	)
	if err := rows.Scan(
		&item.ID,
		&item.ResourceType,
		&item.ResourceSubtype,
		&item.Name,
		&item.DisplayName,
		&item.EnvironmentID,
		&item.OwnerID,
		&item.LifecycleStatus,
		&manualHealth,
		&item.Origin,
		&rawLabels,
		&item.CreatedAt,
		&item.UpdatedAt,
		&archivedAt,
		&archivedBy,
		&archiveReason,
		&clusterId,
	); err != nil {
		return model.Resource{}, err
	}
	if archivedAt.Valid {
		item.ArchivedAt = &archivedAt.Time
	}
	if archivedBy.Valid {
		v := uint64(archivedBy.Int64)
		item.ArchivedBy = &v
	}
	if archiveReason.Valid {
		item.ArchiveReason = &archiveReason.String
	}
	if clusterId.Valid {
		v := uint64(clusterId.Int64)
		item.ClusterId = &v
	}
	setManualHealthOverride(&item, manualHealth)
	if rawLabels == "" || rawLabels == "null" {
		item.Labels = map[string]string{}
	} else if err := json.Unmarshal([]byte(rawLabels), &item.Labels); err != nil {
		return model.Resource{}, err
	}
	return item, nil
}

func attachResourceIdentities(ctx context.Context, q resourceIdentityQueryer, items []model.Resource) error {
	if len(items) == 0 {
		return nil
	}
	index := make(map[uint64]int, len(items))
	args := make([]any, len(items))
	for i := range items {
		items[i].Aliases = []string{}
		items[i].ExternalIdentifiers = []model.ResourceExternalIdentifier{}
		items[i].Source = string(items[i].Origin)
		index[items[i].ID] = i
		args[i] = items[i].ID
	}
	aliasRows, err := q.QueryContext(ctx, `select resource_id, alias from resource_aliases where resource_id in (`+buildInClause(len(items))+`) order by resource_id, alias`, args...)
	if err != nil {
		return fmt.Errorf("list aliases: %w", err)
	}
	defer aliasRows.Close()
	for aliasRows.Next() {
		var resourceID uint64
		var alias string
		if err := aliasRows.Scan(&resourceID, &alias); err != nil {
			return err
		}
		if i, ok := index[resourceID]; ok {
			items[i].Aliases = append(items[i].Aliases, alias)
		}
	}
	if err := aliasRows.Err(); err != nil {
		return err
	}
	if err := aliasRows.Close(); err != nil {
		return err
	}

	identifierRows, err := q.QueryContext(ctx, `select resource_id, external_system, external_value from resource_external_identifiers where resource_id in (`+buildInClause(len(items))+`) order by resource_id, external_system, external_value`, args...)
	if err != nil {
		return fmt.Errorf("list external identifiers: %w", err)
	}
	defer identifierRows.Close()
	for identifierRows.Next() {
		var resourceID uint64
		var identifier model.ResourceExternalIdentifier
		if err := identifierRows.Scan(&resourceID, &identifier.System, &identifier.Value); err != nil {
			return err
		}
		if i, ok := index[resourceID]; ok {
			items[i].ExternalIdentifiers = append(items[i].ExternalIdentifiers, identifier)
			if identifier.System == "legacy" {
				items[i].ExternalID = identifier.Value
			}
		}
	}
	return identifierRows.Err()
}

func (r *ResourceRepository) attachProfileSummaries(ctx context.Context, items []model.Resource) error {
	if len(items) == 0 {
		return nil
	}
	index := make(map[uint64]int, len(items))
	byType := map[model.ResourceType][]uint64{}
	for i := range items {
		index[items[i].ID] = i
		switch items[i].ResourceType {
		case model.ResourceTypeDatabaseInstance, model.ResourceTypeDatabaseCluster,
			model.ResourceTypeHost, model.ResourceTypeService, model.ResourceTypeDatabaseProxy:
			byType[items[i].ResourceType] = append(byType[items[i].ResourceType], items[i].ID)
		}
	}
	for typ, ids := range byType {
		if err := r.loadProfileSummariesByType(ctx, typ, ids, items, index); err != nil {
			return err
		}
	}
	return nil
}

func (r *ResourceRepository) loadProfileSummariesByType(ctx context.Context, typ model.ResourceType, ids []uint64, items []model.Resource, index map[uint64]int) error {
	if len(ids) == 0 {
		return nil
	}
	args := uint64Args(ids)
	in := buildInClause(len(ids))
	var (
		query string
		scan  func(rows *sql.Rows) (uint64, *model.ProfileSummary, error)
	)
	switch typ {
	case model.ResourceTypeDatabaseInstance:
		query = `select resource_id, engine, version, host, port, role from resource_profiles_database_instance where resource_id in (` + in + `)`
		scan = func(rows *sql.Rows) (uint64, *model.ProfileSummary, error) {
			var id uint64
			var engine, version, host, role string
			var port int
			if err := rows.Scan(&id, &engine, &version, &host, &port, &role); err != nil {
				return 0, nil, err
			}
			return id, &model.ProfileSummary{Hostname: host, Port: port, Engine: engine, Version: version, Role: role}, nil
		}
	case model.ResourceTypeDatabaseCluster:
		query = `select resource_id, engine from resource_profiles_database_cluster where resource_id in (` + in + `)`
		scan = func(rows *sql.Rows) (uint64, *model.ProfileSummary, error) {
			var id uint64
			var engine string
			if err := rows.Scan(&id, &engine); err != nil {
				return 0, nil, err
			}
			return id, &model.ProfileSummary{Engine: engine}, nil
		}
	case model.ResourceTypeHost:
		query = `select resource_id, hostname, ip_address from resource_profiles_host where resource_id in (` + in + `)`
		scan = func(rows *sql.Rows) (uint64, *model.ProfileSummary, error) {
			var id uint64
			var hostname, ipAddress string
			if err := rows.Scan(&id, &hostname, &ipAddress); err != nil {
				return 0, nil, err
			}
			return id, &model.ProfileSummary{Hostname: hostname, IP: ipAddress}, nil
		}
	case model.ResourceTypeService:
		query = `select resource_id, system_name from resource_profiles_service where resource_id in (` + in + `)`
		scan = func(rows *sql.Rows) (uint64, *model.ProfileSummary, error) {
			var id uint64
			var systemName string
			if err := rows.Scan(&id, &systemName); err != nil {
				return 0, nil, err
			}
			return id, &model.ProfileSummary{Hostname: systemName}, nil
		}
	case model.ResourceTypeDatabaseProxy:
		query = `select resource_id, host, port, role, version from resource_profiles_database_proxy where resource_id in (` + in + `)`
		scan = func(rows *sql.Rows) (uint64, *model.ProfileSummary, error) {
			var id uint64
			var host, role, version string
			var port int
			if err := rows.Scan(&id, &host, &port, &role, &version); err != nil {
				return 0, nil, err
			}
			return id, &model.ProfileSummary{Hostname: host, Port: port, Role: role, Version: version}, nil
		}
	default:
		return nil
	}
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("list %s profile summaries: %w", typ, err)
	}
	defer rows.Close()
	for rows.Next() {
		id, summary, err := scan(rows)
		if err != nil {
			return err
		}
		if i, ok := index[id]; ok {
			items[i].ProfileSummary = summary
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if typ == model.ResourceTypeDatabaseCluster {
		return r.attachClusterNodeCounts(ctx, ids, items, index)
	}
	return nil
}

func (r *ResourceRepository) attachClusterNodeCounts(ctx context.Context, clusterIDs []uint64, items []model.Resource, index map[uint64]int) error {
	rows, err := r.db.QueryContext(ctx,
		`select to_resource_id, count(*) from resource_relations where relation_type = 'member_of' and to_resource_id in (`+buildInClause(len(clusterIDs))+`) group by to_resource_id`,
		uint64Args(clusterIDs)...)
	if err != nil {
		return fmt.Errorf("list cluster node counts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var clusterID uint64
		var nodeCount int
		if err := rows.Scan(&clusterID, &nodeCount); err != nil {
			return err
		}
		if i, ok := index[clusterID]; ok && items[i].ProfileSummary != nil {
			items[i].ProfileSummary.NodeCount = nodeCount
		}
	}
	return rows.Err()
}

func insertResourceIdentityTx(ctx context.Context, tx *sql.Tx, resourceID, environmentID uint64, aliases []string, identifiers []model.ResourceExternalIdentifier) error {
	seenAliases := make(map[string]bool, len(aliases))
	for _, rawAlias := range aliases {
		alias := strings.ToLower(strings.TrimSpace(rawAlias))
		if seenAliases[alias] {
			continue
		}
		seenAliases[alias] = true
		if _, err := tx.ExecContext(ctx, `insert into resource_aliases (resource_id, environment_id, alias) values (?, ?, ?)`, resourceID, environmentID, alias); err != nil {
			if conflict := classifyResourceConflict(err); conflict != nil {
				return conflict
			}
			return fmt.Errorf("insert alias for resource %d: %w", resourceID, err)
		}
	}
	seenIdentifiers := make(map[string]bool, len(identifiers))
	for _, identifier := range identifiers {
		identifier.System = strings.ToLower(strings.TrimSpace(identifier.System))
		identifier.Value = strings.TrimSpace(identifier.Value)
		key := identifier.System + "\x00" + identifier.Value
		if seenIdentifiers[key] {
			continue
		}
		seenIdentifiers[key] = true
		if _, err := tx.ExecContext(ctx, `insert into resource_external_identifiers (resource_id, external_system, external_value) values (?, ?, ?)`, resourceID, identifier.System, identifier.Value); err != nil {
			if conflict := classifyResourceConflict(err); conflict != nil {
				return conflict
			}
			return fmt.Errorf("insert external identifier for resource %d: %w", resourceID, err)
		}
	}
	return nil
}

func replaceResourceIdentityTx(ctx context.Context, tx *sql.Tx, resourceID, environmentID uint64, input model.ResourceUpdateInput) error {
	if input.Aliases != nil {
		if _, err := tx.ExecContext(ctx, `delete from resource_aliases where resource_id = ?`, resourceID); err != nil {
			return fmt.Errorf("delete aliases for resource %d: %w", resourceID, err)
		}
		if err := insertResourceIdentityTx(ctx, tx, resourceID, environmentID, *input.Aliases, nil); err != nil {
			return err
		}
	} else if input.EnvironmentID != nil {
		if _, err := tx.ExecContext(ctx, `update resource_aliases set environment_id = ? where resource_id = ?`, environmentID, resourceID); err != nil {
			if conflict := classifyResourceConflict(err); conflict != nil {
				return conflict
			}
			return fmt.Errorf("move aliases for resource %d: %w", resourceID, err)
		}
	}
	if input.ExternalIdentifiers != nil {
		if _, err := tx.ExecContext(ctx, `delete from resource_external_identifiers where resource_id = ?`, resourceID); err != nil {
			return fmt.Errorf("delete external identifiers for resource %d: %w", resourceID, err)
		}
		if err := insertResourceIdentityTx(ctx, tx, resourceID, environmentID, nil, *input.ExternalIdentifiers); err != nil {
			return err
		}
	}
	return nil
}

func isDuplicateKey(err error) bool {
	var mysqlErr *mysql.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == 1062
}

func classifyResourceConflict(err error) error {
	var mysqlErr *mysql.MySQLError
	if !isDuplicateKey(err) || !errors.As(err, &mysqlErr) {
		return nil
	}
	switch {
	case strings.Contains(mysqlErr.Message, "uq_resource_alias_"):
		return service.ErrResourceAliasConflict
	case strings.Contains(mysqlErr.Message, "uq_resource_external_identifier"):
		return service.ErrResourceExternalIdentifierConflict
	case strings.Contains(mysqlErr.Message, "uq_resource_name_env_type"):
		return service.ErrResourceNameConflict
	default:
		return service.ErrResourceConflict
	}
}

func resourceUpdateStatement(id uint64, input model.ResourceUpdateInput) (string, []any) {
	setClauses := make([]string, 0, 11)
	args := make([]any, 0, 11)
	add := func(column string, value any) {
		setClauses = append(setClauses, column+" = ?")
		args = append(args, value)
	}
	if input.Name != nil {
		add("name", *input.Name)
	}
	if input.ResourceSubtype != nil {
		add("resource_subtype", *input.ResourceSubtype)
	}
	if input.DisplayName != nil {
		add("display_name", *input.DisplayName)
	}
	if input.EnvironmentID != nil {
		add("environment_id", *input.EnvironmentID)
	}
	if input.OwnerID != nil {
		add("owner_id", *input.OwnerID)
	}
	if input.LifecycleStatus != nil {
		add("lifecycle_status", string(*input.LifecycleStatus))
	}
	if input.ClearHealthStatus {
		add("health_status", nil)
	} else if input.HealthStatus != nil {
		add("health_status", string(*input.HealthStatus))
	}
	if input.Labels != nil {
		labelsJSON, _ := json.Marshal(*input.Labels)
		add("labels", string(labelsJSON))
	}
	if len(setClauses) == 0 && input.Aliases == nil && input.ExternalIdentifiers == nil {
		return "", nil
	}
	setClauses = append(setClauses, "updated_at = NOW()")
	args = append(args, id)
	return "update resources set " + strings.Join(setClauses, ", ") + " where id = ?", args
}

func resourceAuditChanges(before model.Resource, input model.ResourceUpdateInput) []model.AuditChange {
	changes := make([]model.AuditChange, 0, 10)
	add := func(field string, old, next any) {
		if old != next {
			changes = append(changes, model.AuditChange{Field: field, Operation: model.AuditChangeUpdate, Before: old, After: next})
		}
	}
	if input.Name != nil {
		add("identity.name", before.Name, *input.Name)
	}
	if input.ResourceSubtype != nil {
		add("identity.resourceSubtype", before.ResourceSubtype, *input.ResourceSubtype)
	}
	if input.DisplayName != nil {
		add("identity.displayName", before.DisplayName, *input.DisplayName)
	}
	if input.EnvironmentID != nil {
		add("environmentId", before.EnvironmentID, *input.EnvironmentID)
	}
	if input.OwnerID != nil {
		add("ownerId", before.OwnerID, *input.OwnerID)
	}
	if input.LifecycleStatus != nil {
		add("lifecycleStatus", before.LifecycleStatus, string(*input.LifecycleStatus))
	}
	if input.ClearHealthStatus {
		if before.ManualHealthOverride != nil {
			changes = append(changes, model.AuditChange{Field: "manualHealthOverride", Operation: model.AuditChangeRemove, Before: string(*before.ManualHealthOverride)})
		}
	} else if input.HealthStatus != nil {
		if before.ManualHealthOverride == nil {
			changes = append(changes, model.AuditChange{Field: "manualHealthOverride", Operation: model.AuditChangeAdd, After: string(*input.HealthStatus)})
		} else {
			add("manualHealthOverride", string(*before.ManualHealthOverride), string(*input.HealthStatus))
		}
	}
	if input.Aliases != nil && !reflect.DeepEqual(before.Aliases, *input.Aliases) {
		changes = append(changes, model.AuditChange{Field: "identity.aliases", Operation: model.AuditChangeUpdate, Before: before.Aliases, After: *input.Aliases})
	}
	if input.ExternalIdentifiers != nil && !reflect.DeepEqual(before.ExternalIdentifiers, *input.ExternalIdentifiers) {
		changes = append(changes, model.AuditChange{Field: "identity.externalIdentifiers", Operation: model.AuditChangeUpdate, Before: before.ExternalIdentifiers, After: *input.ExternalIdentifiers})
	}
	if input.Labels != nil {
		beforeKeys := make([]string, 0, len(before.Labels))
		for key := range before.Labels {
			beforeKeys = append(beforeKeys, key)
		}
		sort.Strings(beforeKeys)
		for _, key := range beforeKeys {
			old := before.Labels[key]
			next, ok := (*input.Labels)[key]
			switch {
			case !ok:
				changes = append(changes, model.AuditChange{Field: "labels." + key, Operation: model.AuditChangeRemove, Before: old})
			case next != old:
				changes = append(changes, model.AuditChange{Field: "labels." + key, Operation: model.AuditChangeUpdate, Before: old, After: next})
			}
		}
		afterKeys := make([]string, 0, len(*input.Labels))
		for key := range *input.Labels {
			afterKeys = append(afterKeys, key)
		}
		sort.Strings(afterKeys)
		for _, key := range afterKeys {
			next := (*input.Labels)[key]
			if _, ok := before.Labels[key]; !ok {
				changes = append(changes, model.AuditChange{Field: "labels." + key, Operation: model.AuditChangeAdd, After: next})
			}
		}
	}
	return changes
}

func auditMapChanges(prefix string, before, after map[string]any) []model.AuditChange {
	keys := make([]string, 0, len(before)+len(after))
	seen := make(map[string]bool, len(before)+len(after))
	for key := range before {
		seen[key] = true
		keys = append(keys, key)
	}
	for key := range after {
		if !seen[key] {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	changes := make([]model.AuditChange, 0, len(keys))
	for _, key := range keys {
		old, hadOld := before[key]
		next, hasNext := after[key]
		switch {
		case !hadOld:
			changes = append(changes, model.AuditChange{Field: prefix + key, Operation: model.AuditChangeAdd, After: next})
		case !hasNext:
			changes = append(changes, model.AuditChange{Field: prefix + key, Operation: model.AuditChangeRemove, Before: old})
		case !reflect.DeepEqual(old, next):
			changes = append(changes, model.AuditChange{Field: prefix + key, Operation: model.AuditChangeUpdate, Before: old, After: next})
		}
	}
	return changes
}

func insertInventoryAuditTx(ctx context.Context, tx *sql.Tx, actorUserID, targetResourceID uint64, eventType string, changes []model.AuditChange) error {
	changesJSON, err := json.Marshal(changes)
	if err != nil {
		return fmt.Errorf("marshal inventory audit changes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `insert into audit_events
		(actor_user_id, target_resource_id, event_type, result, changes)
		values (?, ?, ?, 'success', ?)`, actorUserID, targetResourceID, eventType, changesJSON); err != nil {
		return fmt.Errorf("insert inventory audit event: %w", err)
	}
	return nil
}

func (r *ResourceRepository) ArchiveResource(ctx context.Context, id uint64, reason string) (*model.Resource, error) {
	query := `update resources set archived_at = NOW(6), archived_by = NULL, archive_reason = ? where id = ? and archived_at is null`
	_, err := r.db.ExecContext(ctx, query, reason, id)
	if err != nil {
		return nil, fmt.Errorf("archive resource %d: %w", id, err)
	}

	return r.GetResourceContext(ctx, id)
}

func (r *ResourceRepository) ArchiveResourceWithAudit(ctx context.Context, id uint64, reason string, actorUserID uint64, eventType string) (*model.Resource, error) {
	if actorUserID == 0 || eventType == "" {
		return nil, errors.New("inventory audit actor and event type are required")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin archive resource transaction: %w", err)
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `update resources set archived_at = NOW(6), archived_by = ?, archive_reason = ? where id = ? and archived_at is null`, actorUserID, reason, id)
	if err != nil {
		return nil, fmt.Errorf("archive resource %d: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("archive resource %d rows affected: %w", id, err)
	}
	if affected > 0 {
		changes := []model.AuditChange{
			{Field: "archived", Operation: model.AuditChangeUpdate, Before: false, After: true},
		}
		if reason != "" {
			changes = append(changes, model.AuditChange{Field: "archiveReason", Operation: model.AuditChangeAdd, After: reason})
		}
		if err := insertInventoryAuditTx(ctx, tx, actorUserID, id, eventType, changes); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit archive resource transaction: %w", err)
	}
	return r.GetResourceContext(ctx, id)
}

func (r *ResourceRepository) UnarchiveResource(ctx context.Context, id uint64) (*model.Resource, error) {
	query := `update resources set archived_at = NULL, archived_by = NULL, archive_reason = NULL where id = ? and archived_at is not null`
	_, err := r.db.ExecContext(ctx, query, id)
	if err != nil {
		return nil, fmt.Errorf("unarchive resource %d: %w", id, err)
	}

	return r.GetResourceContext(ctx, id)
}

func (r *ResourceRepository) UnarchiveResourceWithAudit(ctx context.Context, id uint64, actorUserID uint64, eventType string) (*model.Resource, error) {
	if actorUserID == 0 || eventType == "" {
		return nil, errors.New("inventory audit actor and event type are required")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin unarchive resource transaction: %w", err)
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `update resources set archived_at = NULL, archived_by = NULL, archive_reason = NULL where id = ? and archived_at is not null`, id)
	if err != nil {
		return nil, fmt.Errorf("unarchive resource %d: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("unarchive resource %d rows affected: %w", id, err)
	}
	if affected > 0 {
		changes := []model.AuditChange{
			{Field: "archived", Operation: model.AuditChangeUpdate, Before: true, After: false},
		}
		if err := insertInventoryAuditTx(ctx, tx, actorUserID, id, eventType, changes); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit unarchive resource transaction: %w", err)
	}
	return r.GetResourceContext(ctx, id)
}

type resourceScanner interface {
	Scan(dest ...any) error
}

func scanResource(scanner resourceScanner) (model.Resource, error) {
	var (
		item          model.Resource
		rawLabels     string
		manualHealth  sql.NullString
		archivedAt    sql.NullTime
		archivedBy    sql.NullInt64
		archiveReason sql.NullString
	)

	err := scanner.Scan(
		&item.ID,
		&item.ResourceType,
		&item.ResourceSubtype,
		&item.Name,
		&item.DisplayName,
		&item.EnvironmentID,
		&item.OwnerID,
		&item.LifecycleStatus,
		&manualHealth,
		&item.Origin,
		&rawLabels,
		&item.CreatedAt,
		&item.UpdatedAt,
		&archivedAt,
		&archivedBy,
		&archiveReason,
	)
	if err != nil {
		return model.Resource{}, err
	}

	if archivedAt.Valid {
		item.ArchivedAt = &archivedAt.Time
	}
	if archivedBy.Valid {
		archivedByValue := uint64(archivedBy.Int64)
		item.ArchivedBy = &archivedByValue
	}
	if archiveReason.Valid {
		item.ArchiveReason = &archiveReason.String
	}
	setManualHealthOverride(&item, manualHealth)

	if rawLabels == "" || rawLabels == "null" {
		item.Labels = map[string]string{}
		item.Source = string(item.Origin)
		return item, nil
	}

	if err := json.Unmarshal([]byte(rawLabels), &item.Labels); err != nil {
		return model.Resource{}, err
	}
	item.Source = string(item.Origin)

	return item, nil
}

func setManualHealthOverride(resource *model.Resource, value sql.NullString) {
	if value.Valid {
		override := model.HealthStatus(value.String)
		resource.ManualHealthOverride = &override
	}
}

func (r *ResourceRepository) attachHealthObservations(ctx context.Context, resources []model.Resource) error {
	return r.attachHealthObservationsWith(ctx, r.db, resources)
}

func (r *ResourceRepository) attachHealthObservationsWith(ctx context.Context, q resourceRowQueryer, resources []model.Resource) error {
	if len(resources) == 0 {
		return nil
	}
	ids := make([]uint64, len(resources))
	byID := make(map[uint64][]model.HealthObservation, len(resources))
	args := make([]any, len(resources))
	for i := range resources {
		ids[i] = resources[i].ID
		args[i] = resources[i].ID
	}
	rows, err := q.QueryContext(ctx, `select resource_id, health_status, observed_at, observer
		from resource_health_observations where resource_id in (`+buildInClause(len(ids))+`)`, args...)
	if err != nil {
		return fmt.Errorf("list health observations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var resourceID uint64
		var observation model.HealthObservation
		if err := rows.Scan(&resourceID, &observation.Status, &observation.ObservedAt, &observation.Observer); err != nil {
			return fmt.Errorf("scan health observation: %w", err)
		}
		byID[resourceID] = append(byID[resourceID], observation)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("list health observations: %w", err)
	}
	now := time.Now()
	for i := range resources {
		status, freshness, observedAt, observer := model.ResolveHealth(
			now,
			r.healthThresholds.For(resources[i].ResourceType),
			resources[i].ManualHealthOverride,
			byID[resources[i].ID],
		)
		resources[i].HealthStatus = string(status)
		resources[i].HealthFreshness = freshness
		resources[i].HealthObservedAt = observedAt
		resources[i].HealthObserver = observer
	}
	return nil
}

func (r *ResourceRepository) buildProfileSummary(ctx context.Context, resourceID uint64, resourceType model.ResourceType) *model.ProfileSummary {
	switch resourceType {
	case model.ResourceTypeDatabaseInstance:
		return r.buildInstanceProfileSummary(ctx, resourceID)
	case model.ResourceTypeDatabaseCluster:
		return r.buildClusterProfileSummary(ctx, resourceID)
	case model.ResourceTypeHost:
		return r.buildHostProfileSummary(ctx, resourceID)
	case model.ResourceTypeService:
		return r.buildServiceProfileSummary(ctx, resourceID)
	case model.ResourceTypeDatabaseProxy:
		return r.buildDatabaseProxyProfileSummary(ctx, resourceID)
	default:
		return nil
	}
}

func (r *ResourceRepository) buildInstanceProfileSummary(ctx context.Context, id uint64) *model.ProfileSummary {
	var engine, version, host, role string
	var port int
	err := r.db.QueryRowContext(ctx,
		`select engine, version, host, port, role from resource_profiles_database_instance where resource_id = ?`,
		id,
	).Scan(&engine, &version, &host, &port, &role)
	if err != nil {
		return nil
	}
	return &model.ProfileSummary{
		Hostname: host,
		Port:     port,
		Engine:   engine,
		Version:  version,
		Role:     role,
	}
}

func (r *ResourceRepository) buildClusterProfileSummary(ctx context.Context, id uint64) *model.ProfileSummary {
	var engine string
	err := r.db.QueryRowContext(ctx,
		`select engine from resource_profiles_database_cluster where resource_id = ?`,
		id,
	).Scan(&engine)
	if err != nil {
		return nil
	}
	var nodeCount int
	r.db.QueryRowContext(ctx,
		`select count(*) from resource_relations where to_resource_id = ? and relation_type = 'member_of'`,
		id,
	).Scan(&nodeCount)
	return &model.ProfileSummary{
		Engine:    engine,
		NodeCount: nodeCount,
	}
}

func (r *ResourceRepository) buildHostProfileSummary(ctx context.Context, id uint64) *model.ProfileSummary {
	var hostname, ipAddress string
	err := r.db.QueryRowContext(ctx,
		`select hostname, ip_address from resource_profiles_host where resource_id = ?`,
		id,
	).Scan(&hostname, &ipAddress)
	if err != nil {
		return nil
	}
	return &model.ProfileSummary{
		Hostname: hostname,
		IP:       ipAddress,
	}
}

func (r *ResourceRepository) buildServiceProfileSummary(ctx context.Context, id uint64) *model.ProfileSummary {
	var systemName string
	err := r.db.QueryRowContext(ctx,
		`select system_name from resource_profiles_service where resource_id = ?`,
		id,
	).Scan(&systemName)
	if err != nil {
		return nil
	}
	return &model.ProfileSummary{
		Hostname: systemName,
	}
}

func (r *ResourceRepository) buildDatabaseProxyProfileSummary(ctx context.Context, id uint64) *model.ProfileSummary {
	var host, role, version string
	var port int
	err := r.db.QueryRowContext(ctx,
		`select host, port, role, version from resource_profiles_database_proxy where resource_id = ?`,
		id,
	).Scan(&host, &port, &role, &version)
	if err != nil {
		return nil
	}
	return &model.ProfileSummary{
		Hostname: host,
		Port:     port,
		Role:     role,
		Version:  version,
	}
}

// attachDatabaseOperationalSummaries batch-fetches cluster member rollups for
// database_cluster resources in the given list. Member-health rollup failure
// is fail-closed so ListResources cannot look calm with missing counts.
func (r *ResourceRepository) attachDatabaseOperationalSummaries(ctx context.Context, items []model.Resource) error {
	var clusterIDs []uint64
	for _, item := range items {
		if item.ResourceType == model.ResourceTypeDatabaseCluster {
			clusterIDs = append(clusterIDs, item.ID)
		}
	}
	if len(clusterIDs) == 0 {
		return nil
	}

	summaries, err := r.fetchDatabaseOperationalSummaries(ctx, clusterIDs)
	if err != nil {
		return err
	}
	for i := range items {
		if s, ok := summaries[items[i].ID]; ok {
			items[i].DatabaseOperationalSummary = s
		}
	}
	return nil
}

// fetchDatabaseOperationalSummaries computes operational rollups for the given
// cluster IDs in a single batch query. Role counts stay optional; member
// health and observation attachment are required.
func (r *ResourceRepository) fetchDatabaseOperationalSummaries(ctx context.Context, clusterIDs []uint64) (map[uint64]*model.DatabaseOperationalSummary, error) {
	if len(clusterIDs) == 0 {
		return map[uint64]*model.DatabaseOperationalSummary{}, nil
	}
	ph := buildInClause(len(clusterIDs))
	args := make([]any, len(clusterIDs))
	for i, id := range clusterIDs {
		args[i] = id
	}

	memberQuery := `SELECT
		rr.to_resource_id AS cluster_id,
		child.id,
		child.display_name,
		child.resource_type,
		child.lifecycle_status,
		child.health_status
	FROM resource_relations rr
	JOIN resources child ON child.id = rr.from_resource_id
	WHERE rr.relation_type = 'member_of'
	  AND rr.to_resource_id IN (` + ph + `)`

	rows, err := r.db.QueryContext(ctx, memberQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("fetch database operational summaries: %w", err)
	}

	type counts struct {
		memberCount         int64
		criticalMemberCount int64
		warningMemberCount  int64
		stoppedMemberCount  int64
		degradedMemberCount int64
	}
	type member struct {
		clusterID uint64
		resource  model.Resource
	}
	type worstInfo struct {
		id            int64
		name          string
		status        string
		healthRank    int
		lifecycleRank int
	}
	members := make([]member, 0)
	healthResources := make([]model.Resource, 0)
	countMap := make(map[uint64]*counts)
	for rows.Next() {
		var item member
		var manualHealth sql.NullString
		if err := rows.Scan(
			&item.clusterID,
			&item.resource.ID,
			&item.resource.DisplayName,
			&item.resource.ResourceType,
			&item.resource.LifecycleStatus,
			&manualHealth,
		); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan database operational summaries: %w", err)
		}
		setManualHealthOverride(&item.resource, manualHealth)
		members = append(members, item)
		healthResources = append(healthResources, item.resource)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("read database operational summaries: %w", err)
	}
	rows.Close()
	if err := r.attachHealthObservations(ctx, healthResources); err != nil {
		return nil, fmt.Errorf("attach cluster member health observations: %w", err)
	}
	worstMap := make(map[uint64]*worstInfo)
	for i, item := range members {
		resource := healthResources[i]
		c := countMap[item.clusterID]
		if c == nil {
			c = &counts{}
			countMap[item.clusterID] = c
		}
		c.memberCount++
		switch resource.HealthStatus {
		case string(model.HealthStatusCritical):
			c.criticalMemberCount++
		case string(model.HealthStatusWarning):
			c.warningMemberCount++
		}
		if resource.LifecycleStatus == "stopped" {
			c.stoppedMemberCount++
		} else if resource.LifecycleStatus == "degraded" {
			c.degradedMemberCount++
		}

		healthRank := 1
		switch resource.HealthStatus {
		case string(model.HealthStatusCritical):
			healthRank = 4
		case string(model.HealthStatusWarning):
			healthRank = 3
		case string(model.HealthStatusUnknown):
			healthRank = 2
		}
		lifecycleRank := 0
		status := resource.HealthStatus
		if resource.LifecycleStatus == "stopped" {
			lifecycleRank = 2
			if status == "healthy" || status == "" {
				status = "stopped"
			}
		} else if resource.LifecycleStatus == "degraded" {
			lifecycleRank = 1
			if status == "healthy" || status == "" {
				status = "degraded"
			}
		}
		current := worstMap[item.clusterID]
		if current == nil || healthRank > current.healthRank ||
			(healthRank == current.healthRank && lifecycleRank > current.lifecycleRank) ||
			(healthRank == current.healthRank && lifecycleRank == current.lifecycleRank && resource.DisplayName < current.name) {
			worstMap[item.clusterID] = &worstInfo{
				id:            int64(resource.ID),
				name:          resource.DisplayName,
				status:        status,
				healthRank:    healthRank,
				lifecycleRank: lifecycleRank,
			}
		}
	}

	// Fetch role counts from instance profiles.
	roleQuery := `SELECT
		rr.to_resource_id AS cluster_id,
		SUM(CASE WHEN LOWER(pi.role) IN ('primary','master','writer') THEN 1 ELSE 0 END) AS primary_count,
		SUM(CASE WHEN LOWER(pi.role) IN ('replica','secondary','reader') THEN 1 ELSE 0 END) AS replica_count,
		SUM(CASE WHEN pi.role IS NULL OR pi.role = '' THEN 1 ELSE 0 END) AS unknown_role_count
	FROM resource_relations rr
	JOIN resources child ON child.id = rr.from_resource_id
	LEFT JOIN resource_profiles_database_instance pi ON pi.resource_id = child.id
	WHERE rr.relation_type = 'member_of'
	  AND rr.to_resource_id IN (` + ph + `)
	GROUP BY rr.to_resource_id`

	roleRows, err := r.db.QueryContext(ctx, roleQuery, args...)
	if err != nil {
		// Non-fatal: role data is optional.
		roleRows = nil
	}
	type roleCounts struct {
		primaryCount     int64
		replicaCount     int64
		unknownRoleCount int64
	}
	roleMap := make(map[uint64]*roleCounts)
	if roleRows != nil {
		for roleRows.Next() {
			var cid uint64
			var rc roleCounts
			if err := roleRows.Scan(&cid, &rc.primaryCount, &rc.replicaCount, &rc.unknownRoleCount); err != nil {
				break
			}
			roleMap[cid] = &rc
		}
		roleRows.Close()
	}

	result := make(map[uint64]*model.DatabaseOperationalSummary, len(clusterIDs))
	for _, cid := range clusterIDs {
		c, ok := countMap[cid]
		if !ok {
			continue
		}
		s := &model.DatabaseOperationalSummary{
			MemberCount:         c.memberCount,
			CriticalMemberCount: c.criticalMemberCount,
			WarningMemberCount:  c.warningMemberCount,
			StoppedMemberCount:  c.stoppedMemberCount,
			DegradedMemberCount: c.degradedMemberCount,
		}
		if rc, ok := roleMap[cid]; ok {
			s.PrimaryMemberCount = rc.primaryCount
			s.ReplicaMemberCount = rc.replicaCount
			s.UnknownRoleCount = rc.unknownRoleCount
		}
		if w, ok := worstMap[cid]; ok {
			s.WorstMemberID = &w.id
			s.WorstMemberName = w.name
			s.WorstMemberStatus = w.status
		}
		result[cid] = s
	}
	return result, nil
}

// buildDatabaseOperationalSummary computes a rollup for a single cluster.
func (r *ResourceRepository) buildDatabaseOperationalSummary(ctx context.Context, clusterID uint64) (*model.DatabaseOperationalSummary, error) {
	summaries, err := r.fetchDatabaseOperationalSummaries(ctx, []uint64{clusterID})
	if err != nil {
		return nil, err
	}
	return summaries[clusterID], nil
}
