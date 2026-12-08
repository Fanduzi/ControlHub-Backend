// Package mysql provides MySQL-backed repository implementations.
package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/readmodel"
	"github.com/fan/controlhub/internal/service"
)

type ResourceRepository struct {
	db               *sql.DB
	healthThresholds model.HealthFreshnessThresholds
	readModel        *readmodel.Store

	overviewMu      sync.RWMutex
	overviewVersion uint64
	overviewCache   map[uint64]cachedOverviewSummary
}

func NewResourceRepository(db *sql.DB, thresholds ...model.HealthFreshnessThresholds) *ResourceRepository {
	repo := &ResourceRepository{db: db}
	if len(thresholds) > 0 {
		repo.healthThresholds = thresholds[0]
	}
	return repo
}

// WithReadModel attaches the RCU control-plane store for in-memory CMDB text
// search, epoch-invalidated overview caching, and synchronous write-through
// refresh on every resource, profile, health, override, and ingestion mutation.
func (r *ResourceRepository) WithReadModel(store *readmodel.Store) *ResourceRepository {
	r.readModel = store
	return r
}

func notifyReadModel(ctx context.Context, db *sql.DB, store *readmodel.Store) {
	if store != nil {
		_ = store.BumpAndRefresh(ctx)
		return
	}
	_ = readmodel.NotifyDB(ctx, db)
}

func (r *ResourceRepository) notifyReadModel(ctx context.Context) {
	notifyReadModel(ctx, r.db, r.readModel)
}

const resourceColumns = `id, resource_type, resource_subtype, name, display_name,
       environment_id, owner_id, lifecycle_status, health_status,
       origin, labels, created_at, updated_at,
       archived_at, archived_by, archive_reason`

func (r *ResourceRepository) ListResources(ctx context.Context, q model.ResourceListQuery) ([]model.Resource, int, error) {
	var conds []string
	var args []any

	if len(q.IDs) > 0 {
		ph := buildInClause(len(q.IDs))
		conds = append(conds, "r.id in ("+ph+")")
		for _, v := range q.IDs {
			args = append(args, v)
		}
	}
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
		usedReadModelSearch := false
		if r.readModel != nil {
			if matchedIDs, err := r.readModel.SearchResourceIDs(ctx, q.Query); err == nil {
				usedReadModelSearch = true
				if len(matchedIDs) == 0 {
					return []model.Resource{}, 0, nil
				}
				ph := buildInClause(len(matchedIDs))
				conds = append(conds, "r.id in ("+ph+")")
				for _, v := range matchedIDs {
					args = append(args, v)
				}
			}
		}
		if !usedReadModelSearch {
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
       r.archived_at, r.archived_by, r.archive_reason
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
	if err := attachClusterIDs(ctx, r.db, items); err != nil {
		return nil, 0, err
	}
	if err := attachResourceIdentities(ctx, r.db, items); err != nil {
		return nil, 0, err
	}
	if err := r.attachProfileSummaries(ctx, items); err != nil {
		return nil, 0, err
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
       r.archived_at, r.archived_by, r.archive_reason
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
	if err := r.attachHealthObservations(ctx, items); err != nil {
		return nil, err
	}
	if err := attachClusterIDs(ctx, r.db, items); err != nil {
		return nil, err
	}
	if err := attachResourceIdentities(ctx, r.db, items); err != nil {
		return nil, err
	}
	if err := r.attachProfileSummaries(ctx, items); err != nil {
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
	r.notifyReadModel(ctx)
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
	return scanResource(rows)
}

func attachClusterIDs(ctx context.Context, q resourceRowQueryer, items []model.Resource) error {
	if len(items) == 0 {
		return nil
	}
	byID := make(map[uint64]int, len(items))
	args := make([]any, len(items))
	for i := range items {
		byID[items[i].ID] = i
		args[i] = items[i].ID
	}
	rows, err := q.QueryContext(ctx, `select from_resource_id, min(to_resource_id)
		from resource_relations
		where relation_type = 'member_of' and from_resource_id in (`+buildInClause(len(items))+`)
		group by from_resource_id`, args...)
	if err != nil {
		return fmt.Errorf("attach cluster ids: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var fromID, clusterID uint64
		if err := rows.Scan(&fromID, &clusterID); err != nil {
			return fmt.Errorf("scan cluster id: %w", err)
		}
		if i, ok := byID[fromID]; ok {
			cid := clusterID
			items[i].ClusterId = &cid
		}
	}
	return rows.Err()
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
