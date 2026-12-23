// Package mysql provides MySQL-backed repository implementations.
package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

// QueryTargetRepository reads the query target read model from MySQL. It
// satisfies service.QueryTargetRepository. It is strictly read-only: it never
// mutates resources, profiles, or topology.
type QueryTargetRepository struct {
	db *sql.DB
}

func NewQueryTargetRepository(db *sql.DB) *QueryTargetRepository {
	return &QueryTargetRepository{db: db}
}

// ListQueryTargets returns database_instance resources as raw query targets
// (identity + connection context only). Engine comes from the profile when
// present and falls back to resource_subtype otherwise, so an instance with a
// missing profile still reports an identifiable engine and surfaces as
// missing_connection (host/port gap) instead of disappearing. Host/port still
// come only from the profile. Cluster membership is resolved through the
// member_of relation the same way the resource list resolves cluster_id.
func (r *QueryTargetRepository) ListQueryTargets(ctx context.Context, q model.QueryTargetListQuery) ([]model.QueryTarget, int, error) {
	const resolvedEngine = "coalesce(nullif(p.engine, ''), r.resource_subtype)"

	where := "where r.resource_type = 'database_instance' and r.archived_at is null"
	args := []any{}

	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		where += " and (" + pred + ")"
		args = append(args, predArgs...)
	}

	if q.PersonalOnly {
		where += ` and e.tier in ('staging','development','test')`
		engines := "('mysql','mariadb','percona','tidb')"
		if q.PersonalPGEnabled {
			engines = "('mysql','mariadb','percona','tidb','postgresql')"
		}
		// SQL engines need an enabled credential row. The workbook engines are
		// authorized by their operator approval file instead, which the service
		// evaluates for the token owner before listing them.
		where += ` and ((lower(` + resolvedEngine + `) in ` + engines + ` and exists (select 1 from query_target_credentials qc where qc.resource_id=r.id and qc.enabled=1 and qc.engine=` + resolvedEngine + ` and qc.environment_policy in ('non_prod_only','all_environments'))) or lower(` + resolvedEngine + `) in ('redis','mongodb','clickhouse'))`
	}
	if q.NonProductionCatalog {
		where += ` and e.tier in ('staging','development','test')`
		where += " and lower(" + resolvedEngine + ") in ('mysql','mariadb','percona','tidb','postgresql')"
	}
	if q.TargetID != 0 {
		where += " and r.id = ?"
		args = append(args, q.TargetID)
	}
	if len(q.TargetIDs) > 0 {
		where += " and r.id in (" + buildInClause(len(q.TargetIDs)) + ")"
		for _, id := range q.TargetIDs {
			args = append(args, id)
		}
	}
	if q.Engine != "" {
		where += " and lower(" + resolvedEngine + ") = ?"
		args = append(args, q.Engine)
	}
	if q.EnvironmentID != 0 {
		where += " and r.environment_id = ?"
		args = append(args, q.EnvironmentID)
	}
	if q.Q != "" && q.PersonalOnly {
		where += ` and r.display_name like ? ESCAPE '\\'`
		args = append(args, "%"+escapeLike(q.Q)+"%")
	} else if q.Q != "" {
		pattern := "%" + escapeLike(q.Q) + "%"
		clusterSearchCond := `rr.from_resource_id = r.id and rr.relation_type = 'member_of'`
		var clusterSearchArgs []any
		if cPred, cPredArgs, restricted := accessScopePredicate(ctx, "c"); restricted {
			clusterSearchCond += ` and (` + cPred + `)`
			clusterSearchArgs = cPredArgs
		}
		where += ` and (
			r.name like ? ESCAPE '\\' or r.display_name like ? ESCAPE '\\'
			or ` + resolvedEngine + ` like ? ESCAPE '\\'
			or p.host like ? ESCAPE '\\'
			or e.name like ? ESCAPE '\\'
			or o.name like ? ESCAPE '\\'
			or cast(p.port as char) like ? ESCAPE '\\'
			or (select c.display_name from resource_relations rr
			    join resources c on c.id = rr.to_resource_id
			    where ` + clusterSearchCond + ` limit 1) like ? ESCAPE '\\'
		)`
		args = append(args, pattern, pattern, pattern, pattern, pattern, pattern, pattern)
		args = append(args, clusterSearchArgs...)
		args = append(args, pattern)
	}

	var total int
	countQuery := `select count(*) from resources r
		left join resource_profiles_database_instance p on p.resource_id = r.id
		left join environments e on e.id = r.environment_id
		left join owners o on o.id = r.owner_id
		` + where
	if err := r.db.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count query targets: %w", err)
	}

	dataQuery := `select
		r.id, r.environment_id, r.owner_id, r.name, r.display_name,
		e.name, e.slug, e.tier, o.name,
		` + resolvedEngine + `, p.host, p.port
	from resources r
	left join resource_profiles_database_instance p on p.resource_id = r.id
	left join environments e on e.id = r.environment_id
	left join owners o on o.id = r.owner_id
	` + where + `
	order by `
	if q.NonProductionCatalog {
		dataQuery += `exists (select 1 from query_target_credentials qc where qc.resource_id = r.id and qc.enabled = 1) desc, r.name, r.id`
	} else {
		dataQuery += "r.name"
	}

	if q.Page > 0 && q.PageSize > 0 {
		offset := (q.Page - 1) * q.PageSize
		dataQuery += " limit ? offset ?"
		args = append(args, q.PageSize, offset)
	}

	rows, err := r.db.QueryContext(ctx, dataQuery, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("list query targets: %w", err)
	}
	defer rows.Close()

	items := make([]model.QueryTarget, 0)
	for rows.Next() {
		var (
			id, envID, ownerID                                uint64
			name                                              string
			displayName                                       string
			environmentName, environmentSlug, environmentTier sql.NullString
			ownerName                                         sql.NullString
			engine                                            sql.NullString
			host                                              sql.NullString
			port                                              sql.NullInt64
		)
		if err := rows.Scan(
			&id, &envID, &ownerID, &name, &displayName,
			&environmentName, &environmentSlug, &environmentTier, &ownerName,
			&engine, &host, &port,
		); err != nil {
			return nil, 0, fmt.Errorf("scan query target: %w", err)
		}

		target := model.QueryTarget{
			EnvironmentID:   envID,
			OwnerID:         ownerID,
			EnvironmentSlug: environmentSlug.String,
			EnvironmentTier: environmentTier.String,
			ResourceID:      id,
			ResourceName:    name,
			DisplayName:     displayName,
			ResourceType:    model.ResourceTypeDatabaseInstance,
			ConnectionContext: model.QueryTargetConnectionContext{
				Environment: environmentName.String,
				Owner:       ownerName.String,
				Engine:      engine.String,
				Host:        host.String,
				Port:        int(port.Int64),
			},
		}
		items = append(items, target)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate query targets: %w", err)
	}
	if err := r.attachQueryTargetClusters(ctx, items); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

func (r *QueryTargetRepository) attachQueryTargetClusters(ctx context.Context, items []model.QueryTarget) error {
	if len(items) == 0 {
		return nil
	}
	byID := make(map[uint64]int, len(items))
	args := make([]any, len(items))
	for i := range items {
		byID[items[i].ResourceID] = i
		args[i] = items[i].ResourceID
	}
	query := `select rr.from_resource_id, rr.to_resource_id, c.display_name
		from resource_relations rr
		join resources c on c.id = rr.to_resource_id
		where rr.relation_type = 'member_of' and rr.from_resource_id in (` + buildInClause(len(items)) + `)`
	if cPred, cPredArgs, restricted := accessScopePredicate(ctx, "c"); restricted {
		query += ` and (` + cPred + `)`
		args = append(args, cPredArgs...)
	}
	rows, err := r.db.QueryContext(ctx, query+` order by rr.from_resource_id, rr.to_resource_id`, args...)
	if err != nil {
		return fmt.Errorf("attach query target clusters: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var fromID, clusterID uint64
		var clusterName string
		if err := rows.Scan(&fromID, &clusterID, &clusterName); err != nil {
			return fmt.Errorf("scan query target cluster: %w", err)
		}
		if i, ok := byID[fromID]; ok && items[i].ConnectionContext.ClusterID == 0 {
			items[i].ConnectionContext.ClusterID = clusterID
			items[i].ConnectionContext.ClusterName = clusterName
		}
	}
	return rows.Err()
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
