package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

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
	r.notifyReadModel(ctx)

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
	r.notifyReadModel(ctx)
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
	r.notifyReadModel(ctx)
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

// UpsertHealthObservation stores only the newest evidence from an observer and
// atomically rolls strictly newer observations within the 90-day retention window
// into resource_health_probe_buckets (ADR-4 / [W1-P0-7]).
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
	observedAtUTC := observation.ObservedAt.UTC().Truncate(time.Microsecond)

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin health observation tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var prevObservedAt time.Time
	hasPrev := true
	if err := tx.QueryRowContext(ctx, `
		select observed_at from resource_health_observations
		where resource_id = ? and observer = ?
		for update
	`, resourceID, observation.Observer).Scan(&prevObservedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			hasPrev = false
		} else {
			return fmt.Errorf("lock health observation: %w", err)
		}
	}

	var isNewer bool
	if !hasPrev {
		res, err := tx.ExecContext(ctx, `
			insert ignore into resource_health_observations
				(resource_id, observer, health_status, observed_at)
			values (?, ?, ?, ?)
		`, resourceID, observation.Observer, observation.Status, observedAtUTC)
		if err != nil {
			return fmt.Errorf("insert health observation: %w", err)
		}
		if affected, _ := res.RowsAffected(); affected > 0 {
			isNewer = true
		} else {
			// Concurrent first insert won the race: lock the winner's row to compare observed_at.
			if err := tx.QueryRowContext(ctx, `
				select observed_at from resource_health_observations
				where resource_id = ? and observer = ?
				for update
			`, resourceID, observation.Observer).Scan(&prevObservedAt); err != nil {
				return fmt.Errorf("relock health observation: %w", err)
			}
			hasPrev = true
		}
	}
	if hasPrev {
		isNewer = observedAtUTC.After(prevObservedAt.UTC())
		if !observedAtUTC.Before(prevObservedAt.UTC()) {
			if _, err := tx.ExecContext(ctx, `
				update resource_health_observations
				set health_status = ?, observed_at = ?
				where resource_id = ? and observer = ?
			`, observation.Status, observedAtUTC, resourceID, observation.Observer); err != nil {
				return fmt.Errorf("update health observation: %w", err)
			}
		}
	}

	if isNewer {
		nowUTC := time.Now().UTC()
		if !observedAtUTC.Before(nowUTC.Add(-90*24*time.Hour)) && !observedAtUTC.After(nowUTC.Add(5*time.Minute)) {
			bucketStart := observedAtUTC.Truncate(time.Hour)
			var healthyInc, warningInc, criticalInc, unknownInc uint32
			switch observation.Status {
			case model.HealthStatusHealthy:
				healthyInc = 1
			case model.HealthStatusWarning:
				warningInc = 1
			case model.HealthStatusCritical:
				criticalInc = 1
			default:
				unknownInc = 1
			}
			if _, err := tx.ExecContext(ctx, `
				insert into resource_health_probe_buckets
					(resource_id, bucket_start, total_count, healthy_count, warning_count, critical_count, unknown_count)
				values (?, ?, 1, ?, ?, ?, ?)
				on duplicate key update
					total_count = total_count + 1,
					healthy_count = healthy_count + values(healthy_count),
					warning_count = warning_count + values(warning_count),
					critical_count = critical_count + values(critical_count),
					unknown_count = unknown_count + values(unknown_count)
			`, resourceID, bucketStart, healthyInc, warningInc, criticalInc, unknownInc); err != nil {
				return fmt.Errorf("upsert health probe bucket: %w", err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit health observation tx: %w", err)
	}
	r.notifyReadModel(ctx)
	return nil
}

// PruneProbeBuckets removes hourly probe rollup buckets older than cutoff in
// bounded batches using idx_probe_buckets_start (ADR-4 / [W1-P0-7]).
func (r *ResourceRepository) PruneProbeBuckets(ctx context.Context, cutoff time.Time) error {
	if r == nil || r.db == nil {
		return nil
	}
	cutoffUTC := cutoff.UTC().Truncate(time.Hour)
	for i := 0; i < 20; i++ {
		res, err := r.db.ExecContext(ctx, `
			delete from resource_health_probe_buckets
			where bucket_start < ?
			limit 5000
		`, cutoffUTC)
		if err != nil {
			return fmt.Errorf("prune resource health probe buckets: %w", err)
		}
		affected, _ := res.RowsAffected()
		if affected < 5000 {
			return nil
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
	r.notifyReadModel(ctx)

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
	r.notifyReadModel(ctx)
	return r.GetResourceContext(ctx, id)
}

func (r *ResourceRepository) UnarchiveResource(ctx context.Context, id uint64) (*model.Resource, error) {
	query := `update resources set archived_at = NULL, archived_by = NULL, archive_reason = NULL where id = ? and archived_at is not null`
	_, err := r.db.ExecContext(ctx, query, id)
	if err != nil {
		return nil, fmt.Errorf("unarchive resource %d: %w", id, err)
	}
	r.notifyReadModel(ctx)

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
	r.notifyReadModel(ctx)
	return r.GetResourceContext(ctx, id)
}
