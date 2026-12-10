// Package mysql provides MySQL-backed repository implementations.
package mysql

import (
	"context"
	"database/sql"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/readmodel"
)

type DictionaryRepository struct {
	db        *sql.DB
	readModel *readmodel.Store
}

func NewDictionaryRepository(db *sql.DB) *DictionaryRepository {
	return &DictionaryRepository{db: db}
}

// WithReadModel serves environment, owner, and role dictionaries from the
// lock-free RCU control-plane snapshot.
func (r *DictionaryRepository) WithReadModel(store *readmodel.Store) *DictionaryRepository {
	r.readModel = store
	return r
}

func (r *DictionaryRepository) ListEnvironments() ([]model.Environment, error) {
	return r.ListEnvironmentsContext(context.Background())
}

func (r *DictionaryRepository) ListEnvironmentsContext(ctx context.Context) ([]model.Environment, error) {
	if r.readModel != nil {
		return r.readModel.ListEnvironments(ctx)
	}
	query := `
	select id, name, slug, tier, description, created_at
	from environments
	order by name`

	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]model.Environment, 0)
	for rows.Next() {
		var item model.Environment
		if err := rows.Scan(&item.ID, &item.Name, &item.Slug, &item.Tier, &item.Description, &item.CreatedAt); err != nil {
			return nil, err
		}
		item.Tier = item.EffectiveTier()
		items = append(items, item)
	}

	return items, rows.Err()
}

func (r *DictionaryRepository) ListOwners() ([]model.Owner, error) {
	return r.ListOwnersContext(context.Background())
}

func (r *DictionaryRepository) ListOwnersContext(ctx context.Context) ([]model.Owner, error) {
	if r.readModel != nil {
		return r.readModel.ListOwners(ctx)
	}
	query := `
	select id, name, email, created_at
	from owners
	order by name`

	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]model.Owner, 0)
	for rows.Next() {
		var item model.Owner
		if err := rows.Scan(&item.ID, &item.Name, &item.Email, &item.CreatedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}

	return items, rows.Err()
}

func (r *DictionaryRepository) ListRoles() ([]model.Role, error) {
	return r.ListRolesContext(context.Background())
}

func (r *DictionaryRepository) ListRolesContext(ctx context.Context) ([]model.Role, error) {
	if r.readModel != nil {
		return r.readModel.ListRoles(ctx)
	}
	query := `
	select id, name, description, created_at
	from roles
	order by name`

	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]model.Role, 0)
	for rows.Next() {
		var item model.Role
		if err := rows.Scan(&item.ID, &item.Name, &item.Description, &item.CreatedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}

	return items, rows.Err()
}

func (r *DictionaryRepository) ListLifecycleStatuses() ([]model.DictionaryItem, error) {
	return model.LifecycleStatusDictionary(), nil
}

func (r *DictionaryRepository) ListHealthStatuses() ([]model.DictionaryItem, error) {
	return model.HealthStatusDictionary(), nil
}

func (r *DictionaryRepository) ListResourceTypes() ([]model.DictionaryItem, error) {
	return model.ResourceTypeDictionary(), nil
}

func (r *DictionaryRepository) ListRelationTypes() ([]model.DictionaryItem, error) {
	return model.RelationTypeDictionary(), nil
}
