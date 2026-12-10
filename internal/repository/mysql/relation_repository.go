// Package mysql provides MySQL-backed repository implementations.
package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/readmodel"
	"github.com/fan/controlhub/internal/service"
)

type RelationRepository struct {
	db        *sql.DB
	readModel *readmodel.Store
}

func NewRelationRepository(db *sql.DB) *RelationRepository {
	return &RelationRepository{db: db}
}

// WithReadModel attaches the RCU control-plane store so relation mutations
// synchronously advance the control-plane epoch and refresh cached summaries.
func (r *RelationRepository) WithReadModel(store *readmodel.Store) *RelationRepository {
	r.readModel = store
	return r
}

func (r *RelationRepository) ListByResourceID(resourceID uint64) ([]model.ResourceRelation, error) {
	return r.ListByResourceIDContext(context.Background(), resourceID)
}

func (r *RelationRepository) ensureResourceInScope(ctx context.Context, resourceID uint64) error {
	pred, predArgs, restricted := accessScopePredicate(ctx, "r")
	if !restricted {
		return nil
	}
	args := make([]any, 0, 1+len(predArgs))
	args = append(args, resourceID)
	args = append(args, predArgs...)
	var exists int
	err := r.db.QueryRowContext(ctx, `select 1 from resources r where r.id = ? and (`+pred+`)`, args...).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return service.ErrResourceNotFound
	}
	return err
}

func (r *RelationRepository) ListByResourceIDContext(ctx context.Context, resourceID uint64) ([]model.ResourceRelation, error) {
	if err := r.ensureResourceInScope(ctx, resourceID); err != nil {
		return nil, err
	}
	var (
		query string
		args  []any
	)
	if pred, predArgs, restricted := accessScopePredicate(ctx, "rel"); restricted {
		query = `
		select rr.id, rr.from_resource_id, rr.to_resource_id, rr.relation_type, rr.created_at
		from resource_relations rr
		join resources rel on (
			case when rr.from_resource_id = ? then rel.id = rr.to_resource_id
			     else rel.id = rr.from_resource_id end
		)
		where (rr.from_resource_id = ? or rr.to_resource_id = ?) and (` + pred + `)
		order by rr.created_at desc`
		args = append([]any{resourceID, resourceID, resourceID}, predArgs...)
	} else {
		query = `
		select id, from_resource_id, to_resource_id, relation_type, created_at
		from resource_relations
		where from_resource_id = ? or to_resource_id = ?
		order by created_at desc`
		args = []any{resourceID, resourceID}
	}

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]model.ResourceRelation, 0)
	for rows.Next() {
		var item model.ResourceRelation
		if err := rows.Scan(
			&item.ID,
			&item.FromResourceID,
			&item.ToResourceID,
			&item.RelationType,
			&item.CreatedAt,
		); err != nil {
			return nil, err
		}
		items = append(items, item)
	}

	return items, rows.Err()
}

func (r *RelationRepository) ListRelationViewsByResourceID(resourceID uint64) ([]model.ResourceRelationView, error) {
	return r.ListRelationViewsByResourceIDContext(context.Background(), resourceID)
}

func (r *RelationRepository) ListRelationViewsByResourceIDContext(ctx context.Context, resourceID uint64) ([]model.ResourceRelationView, error) {
	if err := r.ensureResourceInScope(ctx, resourceID); err != nil {
		return nil, err
	}
	query := `
	select rr.id, rr.from_resource_id, rr.to_resource_id, rr.relation_type, rr.created_at,
	       rel.id, rel.name, rel.display_name, rel.resource_type, rel.resource_subtype,
	       rel.health_status, rel.lifecycle_status
	from resource_relations rr
	join resources rel on (
	    case when rr.from_resource_id = ? then rel.id = rr.to_resource_id
	         else rel.id = rr.from_resource_id end
	)
	where (rr.from_resource_id = ? or rr.to_resource_id = ?)`
	args := []any{resourceID, resourceID, resourceID}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "rel"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += ` order by rr.created_at desc`

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]model.ResourceRelationView, 0)
	healthResources := make([]model.Resource, 0)
	for rows.Next() {
		var item model.ResourceRelationView
		var manualHealth sql.NullString
		if err := rows.Scan(
			&item.ID,
			&item.FromResourceID,
			&item.ToResourceID,
			&item.RelationType,
			&item.CreatedAt,
			&item.RelatedResourceID,
			&item.RelatedResourceName,
			&item.RelatedResourceDisplayName,
			&item.RelatedResourceType,
			&item.RelatedResourceSubtype,
			&manualHealth,
			&item.RelatedResourceLifecycleStat,
		); err != nil {
			return nil, err
		}
		if item.FromResourceID == resourceID {
			item.Direction = "outgoing"
		} else {
			item.Direction = "incoming"
		}
		healthResource := model.Resource{
			ID:           item.RelatedResourceID,
			ResourceType: model.ResourceType(item.RelatedResourceType),
		}
		setManualHealthOverride(&healthResource, manualHealth)
		healthResources = append(healthResources, healthResource)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if err := NewResourceRepository(r.db).attachHealthObservations(ctx, healthResources); err != nil {
		return nil, err
	}
	for i := range items {
		items[i].RelatedResourceHealthStatus = healthResources[i].HealthStatus
	}
	return items, nil
}

func (r *RelationRepository) ListClusterMembers(clusterID uint64) ([]model.ClusterMemberView, error) {
	return r.ListClusterMembersContext(context.Background(), clusterID)
}

func (r *RelationRepository) ListClusterMembersContext(ctx context.Context, clusterID uint64) ([]model.ClusterMemberView, error) {
	if err := r.ensureResourceInScope(ctx, clusterID); err != nil {
		return nil, err
	}
	query := `
	select m.id, m.name, m.display_name, m.resource_type, m.resource_subtype,
	       m.lifecycle_status, m.health_status
	from resource_relations rr
	join resources m on m.id = rr.from_resource_id
	where rr.to_resource_id = ? and rr.relation_type = 'member_of'`
	args := []any{clusterID}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "m"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += ` order by m.name`

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]model.ClusterMemberView, 0)
	healthResources := make([]model.Resource, 0)
	for rows.Next() {
		var item model.ClusterMemberView
		var manualHealth sql.NullString
		if err := rows.Scan(
			&item.ResourceID,
			&item.Name,
			&item.DisplayName,
			&item.ResourceType,
			&item.ResourceSubtype,
			&item.LifecycleStatus,
			&manualHealth,
		); err != nil {
			return nil, err
		}
		healthResource := model.Resource{
			ID:           item.ResourceID,
			ResourceType: model.ResourceType(item.ResourceType),
		}
		setManualHealthOverride(&healthResource, manualHealth)
		healthResources = append(healthResources, healthResource)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if err := NewResourceRepository(r.db).attachHealthObservations(ctx, healthResources); err != nil {
		return nil, err
	}
	var instanceIDs, hostIDs []uint64
	for i := range items {
		items[i].HealthStatus = healthResources[i].HealthStatus
		switch items[i].ResourceType {
		case "database_instance":
			instanceIDs = append(instanceIDs, items[i].ResourceID)
		case "host":
			hostIDs = append(hostIDs, items[i].ResourceID)
		}
	}
	summaries := make(map[uint64]*model.ProfileSummary, len(instanceIDs)+len(hostIDs))
	if len(instanceIDs) > 0 {
		if err := r.batchFetchInstanceProfileSummaries(ctx, instanceIDs, summaries); err != nil {
			return nil, err
		}
	}
	if len(hostIDs) > 0 {
		if err := r.batchFetchHostProfileSummaries(ctx, hostIDs, summaries); err != nil {
			return nil, err
		}
	}
	for i := range items {
		items[i].ProfileSummary = summaries[items[i].ResourceID]
	}
	return items, nil
}

func (r *RelationRepository) batchFetchInstanceProfileSummaries(ctx context.Context, ids []uint64, out map[uint64]*model.ProfileSummary) error {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := r.db.QueryContext(ctx,
		`select resource_id, engine, version, host, port, role
		 from resource_profiles_database_instance
		 where resource_id in (`+buildInClause(len(ids))+`)`,
		args...,
	)
	if err != nil {
		return fmt.Errorf("batch load cluster member instance profiles: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id                          uint64
			engine, version, host, role string
			port                        int
		)
		if err := rows.Scan(&id, &engine, &version, &host, &port, &role); err != nil {
			return fmt.Errorf("scan cluster member instance profile: %w", err)
		}
		out[id] = &model.ProfileSummary{
			Engine:   engine,
			Version:  version,
			Hostname: host,
			Port:     port,
			Role:     role,
		}
	}
	return rows.Err()
}

func (r *RelationRepository) batchFetchHostProfileSummaries(ctx context.Context, ids []uint64, out map[uint64]*model.ProfileSummary) error {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := r.db.QueryContext(ctx,
		`select resource_id, hostname, ip_address
		 from resource_profiles_host
		 where resource_id in (`+buildInClause(len(ids))+`)`,
		args...,
	)
	if err != nil {
		return fmt.Errorf("batch load cluster member host profiles: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id                  uint64
			hostname, ipAddress string
		)
		if err := rows.Scan(&id, &hostname, &ipAddress); err != nil {
			return fmt.Errorf("scan cluster member host profile: %w", err)
		}
		out[id] = &model.ProfileSummary{
			Hostname: hostname,
			IP:       ipAddress,
		}
	}
	return rows.Err()
}

func (r *RelationRepository) GetResource(id uint64) (*model.Resource, error) {
	return NewResourceRepository(r.db).GetResource(id)
}

func (r *RelationRepository) GetResourceContext(ctx context.Context, id uint64) (*model.Resource, error) {
	return NewResourceRepository(r.db).GetResourceContext(ctx, id)
}

func (r *RelationRepository) GetResourcesByIDsContext(ctx context.Context, ids []uint64) (map[uint64]*model.Resource, error) {
	return NewResourceRepository(r.db).GetResourcesByIDsContext(ctx, ids)
}

func (r *RelationRepository) CreateRelation(ctx context.Context, input model.RelationCreateInput) (*model.ResourceRelation, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin relationship transaction: %w", err)
	}
	defer tx.Rollback()
	if err := lockResourceRows(ctx, tx, input.FromResourceID, input.ToResourceID); err != nil {
		return nil, err
	}
	created, err := insertRelation(ctx, tx, input)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit relationship transaction: %w", err)
	}
	notifyReadModel(ctx, r.db, r.readModel)
	return created, nil
}

func insertRelation(ctx context.Context, execer sqlExecer, input model.RelationCreateInput) (*model.ResourceRelation, error) {
	query := `insert into resource_relations (from_resource_id, to_resource_id, relation_type, created_at)
	values (?, ?, ?, NOW())`

	result, err := execer.ExecContext(ctx, query, input.FromResourceID, input.ToResourceID, input.RelationType)
	if err != nil {
		if isDuplicateKey(err) {
			return nil, service.ErrRelationConflict
		}
		return nil, fmt.Errorf("insert relation: %w", err)
	}

	insertID, err := result.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("relation last insert id: %w", err)
	}

	return &model.ResourceRelation{
		ID:             uint64(insertID),
		FromResourceID: input.FromResourceID,
		ToResourceID:   input.ToResourceID,
		RelationType:   input.RelationType,
		CreatedAt:      time.Now(),
	}, nil
}

func (r *RelationRepository) CreateRelationWithAudit(ctx context.Context, input model.RelationCreateInput, actorUserID uint64, eventType string) (*model.ResourceRelation, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin inventory relationship transaction: %w", err)
	}
	defer tx.Rollback()
	if err := lockResourceRows(ctx, tx, input.FromResourceID, input.ToResourceID); err != nil {
		return nil, err
	}
	created, err := insertRelation(ctx, tx, input)
	if err != nil {
		return nil, err
	}
	field := "relationships." + string(input.RelationType)
	if err := insertInventoryAuditTx(ctx, tx, actorUserID, input.FromResourceID, eventType, []model.AuditChange{{
		Field: field, Operation: model.AuditChangeAdd,
		After: map[string]any{"relatedResourceId": input.ToResourceID, "direction": "outgoing"},
	}}); err != nil {
		return nil, err
	}
	if err := insertInventoryAuditTx(ctx, tx, actorUserID, input.ToResourceID, eventType, []model.AuditChange{{
		Field: field, Operation: model.AuditChangeAdd,
		After: map[string]any{"relatedResourceId": input.FromResourceID, "direction": "incoming"},
	}}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit inventory relationship transaction: %w", err)
	}
	notifyReadModel(ctx, r.db, r.readModel)
	return created, nil
}

func (r *RelationRepository) DeleteRelation(ctx context.Context, relationID uint64) error {
	relation, err := r.getRelation(ctx, relationID)
	if err != nil {
		return err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin relationship transaction: %w", err)
	}
	defer tx.Rollback()
	if err := lockResourceRows(ctx, tx, relation.FromResourceID, relation.ToResourceID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `delete from resource_relations where id = ?`, relationID)
	if err != nil {
		return fmt.Errorf("delete relation: %w", err)
	}
	affected, _ := result.RowsAffected()
	if affected == 0 {
		return service.ErrRelationNotFound
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit relationship transaction: %w", err)
	}
	notifyReadModel(ctx, r.db, r.readModel)
	return nil
}

func (r *RelationRepository) DeleteRelationWithAudit(ctx context.Context, relationID, actorUserID uint64, eventType string) error {
	relation, err := r.getRelation(ctx, relationID)
	if err != nil {
		return err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin inventory relationship transaction: %w", err)
	}
	defer tx.Rollback()
	if err := lockResourceRows(ctx, tx, relation.FromResourceID, relation.ToResourceID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `delete from resource_relations where id = ?`, relationID)
	if err != nil {
		return fmt.Errorf("delete relation: %w", err)
	}
	affected, _ := result.RowsAffected()
	if affected == 0 {
		return service.ErrRelationNotFound
	}
	field := "relationships." + string(relation.RelationType)
	if err := insertInventoryAuditTx(ctx, tx, actorUserID, relation.FromResourceID, eventType, []model.AuditChange{{
		Field: field, Operation: model.AuditChangeRemove,
		Before: map[string]any{"relatedResourceId": relation.ToResourceID, "direction": "outgoing"},
	}}); err != nil {
		return err
	}
	if err := insertInventoryAuditTx(ctx, tx, actorUserID, relation.ToResourceID, eventType, []model.AuditChange{{
		Field: field, Operation: model.AuditChangeRemove,
		Before: map[string]any{"relatedResourceId": relation.FromResourceID, "direction": "incoming"},
	}}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit inventory relationship transaction: %w", err)
	}
	notifyReadModel(ctx, r.db, r.readModel)
	return nil
}

func (r *RelationRepository) getRelation(ctx context.Context, relationID uint64) (model.ResourceRelation, error) {
	var relation model.ResourceRelation
	err := r.db.QueryRowContext(ctx, `select id, from_resource_id, to_resource_id, relation_type, created_at
		from resource_relations where id = ?`, relationID).Scan(
		&relation.ID, &relation.FromResourceID, &relation.ToResourceID, &relation.RelationType, &relation.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return relation, service.ErrRelationNotFound
	}
	if err != nil {
		return relation, fmt.Errorf("get relation: %w", err)
	}
	return relation, nil
}

func (r *RelationRepository) ListRelationsByResourceIDs(ids []uint64) ([]model.ResourceRelation, error) {
	return r.ListRelationsByResourceIDsContext(context.Background(), ids)
}

func (r *RelationRepository) ListRelationsByResourceIDsContext(ctx context.Context, ids []uint64) ([]model.ResourceRelation, error) {
	if len(ids) == 0 {
		return []model.ResourceRelation{}, nil
	}

	placeholders := make([]string, len(ids))
	args := make([]any, len(ids)*2)
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
		args[len(ids)+i] = id
	}

	query := fmt.Sprintf(`
	select id, from_resource_id, to_resource_id, relation_type, created_at
	from resource_relations
	where from_resource_id in (%s) or to_resource_id in (%s)
	order by created_at desc`,
		strings.Join(placeholders, ", "),
		strings.Join(placeholders, ", "),
	)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]model.ResourceRelation, 0)
	for rows.Next() {
		var item model.ResourceRelation
		if err := rows.Scan(
			&item.ID,
			&item.FromResourceID,
			&item.ToResourceID,
			&item.RelationType,
			&item.CreatedAt,
		); err != nil {
			return nil, err
		}
		items = append(items, item)
	}

	return items, rows.Err()
}

func (r *RelationRepository) ListTopologyRelationsByResourceIDs(ctx context.Context, ids []uint64, direction model.TopologyDirection, relationType model.RelationType, limit int) ([]model.ResourceRelation, error) {
	if len(ids) == 0 || limit <= 0 {
		return []model.ResourceRelation{}, nil
	}

	placeholders := make([]string, len(ids))
	args := make([]any, 0, len(ids)*2+2)
	for i := range ids {
		placeholders[i] = "?"
	}

	idsPlaceholder := strings.Join(placeholders, ", ")
	var predicate string
	switch direction {
	case model.TopologyDirectionUpstream:
		predicate = "to_resource_id in (" + idsPlaceholder + ")"
		for _, id := range ids {
			args = append(args, id)
		}
	case model.TopologyDirectionDownstream:
		predicate = "from_resource_id in (" + idsPlaceholder + ")"
		for _, id := range ids {
			args = append(args, id)
		}
	default:
		predicate = "from_resource_id in (" + idsPlaceholder + ") or to_resource_id in (" + idsPlaceholder + ")"
		for _, id := range ids {
			args = append(args, id)
		}
		for _, id := range ids {
			args = append(args, id)
		}
	}
	if relationType != "" {
		predicate = "(" + predicate + ") and relation_type = ?"
		args = append(args, relationType)
	}
	args = append(args, limit)

	query := fmt.Sprintf(`
	select id, from_resource_id, to_resource_id, relation_type, created_at
	from resource_relations
	where %s
	order by relation_type, from_resource_id, to_resource_id, id
	limit ?`,
		predicate,
	)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]model.ResourceRelation, 0)
	for rows.Next() {
		var item model.ResourceRelation
		if err := rows.Scan(
			&item.ID,
			&item.FromResourceID,
			&item.ToResourceID,
			&item.RelationType,
			&item.CreatedAt,
		); err != nil {
			return nil, err
		}
		items = append(items, item)
	}

	return items, rows.Err()
}

func (r *RelationRepository) ListTopologyCandidates(ctx context.Context, environmentID uint64, limit int) ([]model.Resource, error) {
	if limit <= 0 {
		return []model.Resource{}, nil
	}

	now := time.Now().UTC()
	resourceRepo := NewResourceRepository(r.db)
	query := `
		select r.id, r.resource_type, r.resource_subtype, r.name, r.display_name,
			r.environment_id, r.owner_id, r.lifecycle_status, r.health_status, r.labels
		from resources r
		where r.environment_id = ? and r.archived_at is null and (
			r.resource_type in ('service', 'database_cluster', 'database_proxy')
			or r.health_status in ('warning', 'critical')
			or exists (
				select 1 from resource_health_observations rho
				where rho.resource_id = r.id
					and rho.health_status in ('warning', 'critical')
					and rho.observed_at >= ?
			)
		)`
	args := []any{environmentID, now.Add(-model.DefaultHealthFreshnessThreshold)}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += `
		order by case when r.resource_type in ('service', 'database_cluster', 'database_proxy') then 0 else 1 end,
			r.name, r.id
		limit ?`
	args = append(args, limit)
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]model.Resource, 0)
	for rows.Next() {
		var item model.Resource
		var manualHealth sql.NullString
		var rawLabels string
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
			&rawLabels,
		); err != nil {
			return nil, err
		}
		setManualHealthOverride(&item, manualHealth)
		if rawLabels == "" || rawLabels == "null" {
			item.Labels = map[string]string{}
		} else if err := json.Unmarshal([]byte(rawLabels), &item.Labels); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if err := resourceRepo.attachProfileSummaries(ctx, items); err != nil {
		return nil, err
	}

	if err := r.attachTopologyCandidateHealth(ctx, items, now); err != nil {
		return nil, err
	}
	return items, nil
}

func (r *RelationRepository) attachTopologyCandidateHealth(ctx context.Context, items []model.Resource, now time.Time) error {
	if len(items) == 0 {
		return nil
	}

	args := make([]any, 0, len(items)+1)
	args = append(args, now.Add(-model.DefaultHealthFreshnessThreshold))
	for i := range items {
		args = append(args, items[i].ID)
	}
	rows, err := r.db.QueryContext(ctx, `
		select resource_id, health_status, observed_at, observer
		from (
			select resource_id, health_status, observed_at, observer,
				row_number() over (
					partition by resource_id
					order by is_fresh desc,
						case when is_fresh then health_rank else 0 end desc,
						observed_at desc,
						observer
				) observation_rank
			from (
				select resource_id, health_status, observed_at, observer,
					observed_at >= ? is_fresh,
					case health_status
						when 'critical' then 3
						when 'warning' then 2
						when 'unknown' then 1
						else 0
					end health_rank
				from resource_health_observations
				where resource_id in (`+buildInClause(len(items))+`)
			) candidate_observations
		) ranked_observations
		where observation_rank = 1`, args...)
	if err != nil {
		return fmt.Errorf("list topology candidate health: %w", err)
	}
	defer rows.Close()

	selected := make(map[uint64]model.HealthObservation, len(items))
	for rows.Next() {
		var resourceID uint64
		var observation model.HealthObservation
		if err := rows.Scan(&resourceID, &observation.Status, &observation.ObservedAt, &observation.Observer); err != nil {
			return fmt.Errorf("scan topology candidate health: %w", err)
		}
		selected[resourceID] = observation
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("list topology candidate health: %w", err)
	}

	for i := range items {
		var observations []model.HealthObservation
		if observation, ok := selected[items[i].ID]; ok {
			observations = []model.HealthObservation{observation}
		}
		status, freshness, observedAt, observer := model.ResolveHealth(
			now,
			model.DefaultHealthFreshnessThreshold,
			items[i].ManualHealthOverride,
			observations,
		)
		items[i].HealthStatus = string(status)
		items[i].HealthFreshness = freshness
		items[i].HealthObservedAt = observedAt
		items[i].HealthObserver = observer
	}
	return nil
}
