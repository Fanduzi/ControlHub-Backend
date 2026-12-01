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

	if q.PersonalSQLOnly {
		where += ` and e.slug in ('dev','staging') and lower(trim(e.name)) not like 'prod%'`
		engines := "('mysql','tidb')"
		if q.PersonalPGEnabled {
			engines = "('mysql','tidb','postgresql')"
		}
		// SQL engines need an enabled credential row. The workbook engines are
		// authorized by their operator approval file instead, which the service
		// evaluates for the token owner before listing them.
		where += ` and ((lower(` + resolvedEngine + `) in ` + engines + ` and exists (select 1 from query_target_credentials qc where qc.resource_id=r.id and qc.enabled=1 and qc.engine=` + resolvedEngine + ` and qc.environment_policy in ('non_prod_only','all_environments'))) or lower(` + resolvedEngine + `) in ('redis','mongodb','clickhouse'))`
	}
	if q.NonProductionCatalog {
		where += ` and e.slug in ('dev','staging') and lower(trim(e.name)) not like 'prod%'`
		where += " and lower(" + resolvedEngine + ") in ('mysql','tidb','postgresql')"
	}
	if q.TargetID != 0 {
		where += " and r.id = ?"
		args = append(args, q.TargetID)
	}
	if q.Engine != "" {
		where += " and lower(" + resolvedEngine + ") = ?"
		args = append(args, q.Engine)
	}
	if q.EnvironmentID != 0 {
		where += " and r.environment_id = ?"
		args = append(args, q.EnvironmentID)
	}
	if q.Q != "" && q.PersonalSQLOnly {
		where += ` and r.display_name like ? ESCAPE '\\'`
		args = append(args, "%"+escapeLike(q.Q)+"%")
	} else if q.Q != "" {
		pattern := "%" + escapeLike(q.Q) + "%"
		where += ` and (
			r.name like ? ESCAPE '\\' or r.display_name like ? ESCAPE '\\'
			or ` + resolvedEngine + ` like ? ESCAPE '\\'
			or p.host like ? ESCAPE '\\'
			or e.name like ? ESCAPE '\\'
			or o.name like ? ESCAPE '\\'
			or cast(p.port as char) like ? ESCAPE '\\'
			or (select c.display_name from resource_relations rr
			    join resources c on c.id = rr.to_resource_id
			    where rr.from_resource_id = r.id and rr.relation_type = 'member_of' limit 1) like ? ESCAPE '\\'
		)`
		args = append(args, pattern, pattern, pattern, pattern, pattern, pattern, pattern, pattern)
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
		r.id, r.name, r.display_name,
		e.name, e.slug, o.name,
		` + resolvedEngine + `, p.host, p.port,
		(select rr.to_resource_id from resource_relations rr
		 where rr.from_resource_id = r.id and rr.relation_type = 'member_of' limit 1) as cluster_id,
		(select c.display_name from resource_relations rr
		 join resources c on c.id = rr.to_resource_id
		 where rr.from_resource_id = r.id and rr.relation_type = 'member_of' limit 1) as cluster_name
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
			id                               uint64
			name                             string
			displayName                      string
			environmentName, environmentSlug sql.NullString
			ownerName                        sql.NullString
			engine                           sql.NullString
			host                             sql.NullString
			port                             sql.NullInt64
			clusterID                        sql.NullInt64
			clusterName                      sql.NullString
		)
		if err := rows.Scan(
			&id, &name, &displayName,
			&environmentName, &environmentSlug, &ownerName,
			&engine, &host, &port,
			&clusterID, &clusterName,
		); err != nil {
			return nil, 0, fmt.Errorf("scan query target: %w", err)
		}

		target := model.QueryTarget{
			EnvironmentSlug: environmentSlug.String,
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
		if clusterID.Valid {
			target.ConnectionContext.ClusterID = uint64(clusterID.Int64)
			target.ConnectionContext.ClusterName = clusterName.String
		}
		items = append(items, target)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate query targets: %w", err)
	}
	return items, total, nil
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
