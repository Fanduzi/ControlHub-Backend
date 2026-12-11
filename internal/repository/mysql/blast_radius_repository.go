package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// BlastRadiusRepository provides dedicated per-relation-type impact queries
// and batched provenance/environment/team lookups for BlastRadiusService.
type BlastRadiusRepository struct {
	db        *sql.DB
	relations *RelationRepository
}

// NewBlastRadiusRepository constructs a MySQL-backed BlastRadiusRepository.
func NewBlastRadiusRepository(db *sql.DB, relations *RelationRepository) *BlastRadiusRepository {
	if relations == nil {
		relations = NewRelationRepository(db)
	}
	return &BlastRadiusRepository{db: db, relations: relations}
}

func (r *BlastRadiusRepository) GetResourceContext(ctx context.Context, id uint64) (*model.Resource, error) {
	return r.relations.GetResourceContext(ctx, id)
}

func (r *BlastRadiusRepository) GetResourcesByIDsContext(ctx context.Context, ids []uint64) (map[uint64]*model.Resource, error) {
	return r.relations.GetResourcesByIDsContext(ctx, ids)
}

// ListBlastRadiusRelationsByResourceIDs executes the exact per-relation-type
// impact predicate ([W2-P0-6]), ordering hard impact edges ahead of degraded/risk
// edges so cap truncation preserves highest-impact dependencies first.
func (r *BlastRadiusRepository) ListBlastRadiusRelationsByResourceIDs(ctx context.Context, ids []uint64, limit int) ([]model.ResourceRelation, error) {
	if len(ids) == 0 || limit <= 0 {
		return []model.ResourceRelation{}, nil
	}
	in := buildInClause(len(ids))
	args := make([]any, 0, len(ids)*2+1)
	for _, id := range ids {
		args = append(args, id)
	}
	for _, id := range ids {
		args = append(args, id)
	}
	args = append(args, limit)

	query := fmt.Sprintf(`
		select id, from_resource_id, to_resource_id, relation_type, created_at
		from resource_relations
		where (
			to_resource_id in (%s)
			and relation_type in ('depends_on', 'runs_on', 'points_to', 'fronts')
		) or (
			from_resource_id in (%s)
			and relation_type in ('member_of', 'replicates_to', 'manages')
		)
		order by
			case relation_type
				when 'depends_on' then 1
				when 'runs_on' then 2
				when 'points_to' then 3
				when 'fronts' then 4
				when 'member_of' then 5
				when 'replicates_to' then 6
				when 'manages' then 7
				else 8
			end,
			from_resource_id, to_resource_id, id
		limit ?
	`, in, in)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list blast radius relations: %w", err)
	}
	defer rows.Close()

	items := make([]model.ResourceRelation, 0)
	for rows.Next() {
		var item model.ResourceRelation
		if err := rows.Scan(&item.ID, &item.FromResourceID, &item.ToResourceID, &item.RelationType, &item.CreatedAt); err != nil {
			return nil, err
		}
		item.CreatedAt = item.CreatedAt.UTC()
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *BlastRadiusRepository) GetEnvironmentsByIDs(ctx context.Context, ids []uint64) (map[uint64]model.Environment, error) {
	out := make(map[uint64]model.Environment, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := r.db.QueryContext(ctx, `
		select id, name, slug, tier, description
		from environments
		where id in (`+buildInClause(len(ids))+`)
	`, uint64Args(ids)...)
	if err != nil {
		return nil, fmt.Errorf("load environments for blast radius: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var env model.Environment
		if err := rows.Scan(&env.ID, &env.Name, &env.Slug, &env.Tier, &env.Description); err != nil {
			return nil, err
		}
		out[env.ID] = env
	}
	return out, rows.Err()
}

func (r *BlastRadiusRepository) GetTeamsByOwnerIDs(ctx context.Context, ownerIDs []uint64) (map[uint64]model.TeamSummary, error) {
	out := make(map[uint64]model.TeamSummary, len(ownerIDs))
	if len(ownerIDs) == 0 {
		return out, nil
	}
	rows, err := r.db.QueryContext(ctx, `
		select id, slug, name, description, owner_id
		from teams
		where archived_at is null and owner_id in (`+buildInClause(len(ownerIDs))+`)
		order by id asc
	`, uint64Args(ownerIDs)...)
	if err != nil {
		return nil, fmt.Errorf("load teams by owner for blast radius: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var item model.TeamSummary
		var oid sql.Null[uint64]
		if err := rows.Scan(&item.ID, &item.Slug, &item.Name, &item.Description, &oid); err != nil {
			return nil, err
		}
		if oid.Valid {
			v := oid.V
			item.OwnerID = &v
			if _, exists := out[v]; !exists {
				out[v] = item
			}
		}
	}
	return out, rows.Err()
}

func (r *BlastRadiusRepository) GetGitCatalogProvenanceByResourceIDs(ctx context.Context, resourceIDs []uint64) (map[uint64]*model.GitServiceCatalog, error) {
	out := make(map[uint64]*model.GitServiceCatalog, len(resourceIDs))
	if len(resourceIDs) == 0 {
		return out, nil
	}
	in := buildInClause(len(resourceIDs))
	args := uint64Args(resourceIDs)

	rows, err := r.db.QueryContext(ctx, `
		select catalog.resource_id, catalog.database_resource_id, success.completed_at
		from git_service_catalog catalog
		join collector_scan_ledger success on success.id = catalog.last_success_id
		where catalog.resource_id in (`+in+`)
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("load git service catalog provenance: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var rid, dbResID uint64
		var lastSuccess sql.NullTime
		if err := rows.Scan(&rid, &dbResID, &lastSuccess); err != nil {
			return nil, err
		}
		cat := &model.GitServiceCatalog{
			DatabaseResourceID: dbResID,
		}
		if lastSuccess.Valid {
			cat.LastSuccessAt = lastSuccess.Time.UTC()
		}
		out[rid] = cat
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if len(out) == 0 {
		return out, nil
	}

	depRows, err := r.db.QueryContext(ctx, `
		select resource_id, dependency_resource_id
		from git_service_catalog_dependencies
		where resource_id in (`+in+`)
		order by resource_id asc, dependency_resource_id asc
	`, args...)
	if err != nil {
		if strings.Contains(err.Error(), "doesn't exist") {
			return out, nil
		}
		return nil, fmt.Errorf("load git service catalog dependencies: %w", err)
	}
	defer depRows.Close()
	for depRows.Next() {
		var rid, depID uint64
		if err := depRows.Scan(&rid, &depID); err != nil {
			return nil, err
		}
		if cat, ok := out[rid]; ok {
			cat.DependencyResourceIDs = append(cat.DependencyResourceIDs, depID)
		}
	}
	return out, depRows.Err()
}

var _ service.BlastRadiusRepository = (*BlastRadiusRepository)(nil)
