package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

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
	if err := tx.Commit(); err != nil {
		return err
	}
	r.notifyReadModel(ctx)
	return nil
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
	r.notifyReadModel(ctx)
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
	if err := tx.Commit(); err != nil {
		return err
	}
	r.notifyReadModel(ctx)
	return nil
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
	r.notifyReadModel(ctx)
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
