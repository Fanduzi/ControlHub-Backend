package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// ProbeConfigRepository persists admin-governed read-only health probe configs
// with live AccessScope filtering on reads and atomic audits on mutations.
type ProbeConfigRepository struct {
	db *sql.DB
}

// NewProbeConfigRepository constructs a MySQL-backed ProbeConfigRepository.
func NewProbeConfigRepository(db *sql.DB) *ProbeConfigRepository {
	return &ProbeConfigRepository{db: db}
}

// ListProbeConfigs returns probe configs for visible non-archived resources.
func (r *ProbeConfigRepository) ListProbeConfigs(ctx context.Context, envID *uint64, enabledOnly bool) ([]model.ResourceProbeConfig, error) {
	conds := []string{"r.archived_at is null"}
	var args []any

	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		conds = append(conds, pred)
		args = append(args, predArgs...)
	}
	if envID != nil && *envID > 0 {
		conds = append(conds, "r.environment_id = ?")
		args = append(args, *envID)
	}
	if enabledOnly {
		conds = append(conds, "pc.enabled = 1")
	}

	rows, err := r.db.QueryContext(ctx, `
		select pc.resource_id, r.resource_type, r.name, r.environment_id,
		       pc.protocol, pc.port, pc.path, pc.expected_status, pc.tls_server_name, pc.target_host,
		       pc.enabled, pc.updated_by, pc.created_at, pc.updated_at
		from resource_probe_configs pc
		join resources r on r.id = pc.resource_id
		where `+strings.Join(conds, " and ")+`
		order by pc.resource_id asc
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list resource probe configs: %w", err)
	}
	defer rows.Close()

	items := make([]model.ResourceProbeConfig, 0)
	for rows.Next() {
		item, err := scanResourceProbeConfig(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate resource probe configs: %w", err)
	}
	return items, nil
}

// GetProbeConfig loads the probe config for a single visible resource.
// Out-of-scope or missing resources return service.ErrResourceNotFound (404);
// visible resources without a probe config return service.ErrProbeConfigNotFound (404).
func (r *ProbeConfigRepository) GetProbeConfig(ctx context.Context, resourceID uint64) (*model.ResourceProbeConfig, error) {
	conds := []string{"r.id = ?"}
	args := []any{resourceID}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		conds = append(conds, pred)
		args = append(args, predArgs...)
	}

	var exists int
	if err := r.db.QueryRowContext(ctx, `select 1 from resources r where `+strings.Join(conds, " and "), args...).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrResourceNotFound
		}
		return nil, fmt.Errorf("check resource visibility for probe config: %w", err)
	}

	row := r.db.QueryRowContext(ctx, `
		select pc.resource_id, r.resource_type, r.name, r.environment_id,
		       pc.protocol, pc.port, pc.path, pc.expected_status, pc.tls_server_name, pc.target_host,
		       pc.enabled, pc.updated_by, pc.created_at, pc.updated_at
		from resource_probe_configs pc
		join resources r on r.id = pc.resource_id
		where pc.resource_id = ?
	`, resourceID)
	cfg, err := scanResourceProbeConfig(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrProbeConfigNotFound
		}
		return nil, fmt.Errorf("get resource probe config: %w", err)
	}
	return &cfg, nil
}

// UpsertProbeConfigWithAudit creates or replaces a resource's probe config and
// writes an atomic operational audit entry attributing the admin author.
func (r *ProbeConfigRepository) UpsertProbeConfigWithAudit(ctx context.Context, actorUserID, resourceID uint64, req model.ResourceProbeConfigUpsertRequest) (model.ResourceProbeConfig, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.ResourceProbeConfig{}, fmt.Errorf("begin upsert probe config tx: %w", err)
	}
	defer tx.Rollback()

	var archivedAt sql.NullTime
	var resourceType string
	if err := tx.QueryRowContext(ctx, `select archived_at, resource_type from resources where id = ? for update`, resourceID).Scan(&archivedAt, &resourceType); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ResourceProbeConfig{}, service.ErrResourceNotFound
		}
		return model.ResourceProbeConfig{}, fmt.Errorf("lock resource for probe config upsert: %w", err)
	}
	if archivedAt.Valid {
		return model.ResourceProbeConfig{}, service.ErrResourceArchived
	}
	if req.TargetHost != nil && !model.AllowsProbeConfigTargetHost(model.ResourceType(resourceType)) {
		return model.ResourceProbeConfig{}, &service.ValidationError{
			Message: "invalid resource probe configuration",
			Fields: map[string]string{
				"targetHost": "targetHost is only supported for service, database_cluster, and control_plane_component resources",
			},
		}
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	enabledInt := 0
	if enabled {
		enabledInt = 1
	}

	var portArg, pathArg, expectedStatusArg, tlsServerNameArg, targetHostArg any
	if req.Port != nil {
		portArg = *req.Port
	}
	if req.Path != nil {
		pathArg = *req.Path
	}
	if req.ExpectedStatus != nil {
		expectedStatusArg = *req.ExpectedStatus
	}
	if req.TLSServerName != nil {
		tlsServerNameArg = *req.TLSServerName
	}
	if req.TargetHost != nil {
		targetHostArg = *req.TargetHost
	}

	if _, err := tx.ExecContext(ctx, `
		insert into resource_probe_configs (
			resource_id, protocol, port, path, expected_status, tls_server_name, target_host, enabled, updated_by
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?)
		on duplicate key update
			protocol = values(protocol),
			port = values(port),
			path = values(path),
			expected_status = values(expected_status),
			tls_server_name = values(tls_server_name),
			target_host = values(target_host),
			enabled = values(enabled),
			updated_by = values(updated_by)
	`, resourceID, string(req.Protocol), portArg, pathArg, expectedStatusArg, tlsServerNameArg, targetHostArg, enabledInt, actorUserID); err != nil {
		return model.ResourceProbeConfig{}, fmt.Errorf("upsert resource probe config: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "probeConfig.resourceId", Operation: model.AuditChangeUpdate, After: resourceID},
		{Field: "probeConfig.protocol", Operation: model.AuditChangeUpdate, After: string(req.Protocol)},
		{Field: "probeConfig.enabled", Operation: model.AuditChangeUpdate, After: enabled},
	}
	if req.Port != nil {
		changes = append(changes, model.AuditChange{Field: "probeConfig.port", Operation: model.AuditChangeUpdate, After: *req.Port})
	}
	if req.Path != nil {
		changes = append(changes, model.AuditChange{Field: "probeConfig.path", Operation: model.AuditChangeUpdate, After: *req.Path})
	}
	if req.ExpectedStatus != nil {
		changes = append(changes, model.AuditChange{Field: "probeConfig.expectedStatus", Operation: model.AuditChangeUpdate, After: *req.ExpectedStatus})
	}
	if req.TLSServerName != nil {
		changes = append(changes, model.AuditChange{Field: "probeConfig.tlsServerName", Operation: model.AuditChangeUpdate, After: *req.TLSServerName})
	}
	if req.TargetHost != nil {
		changes = append(changes, model.AuditChange{Field: "probeConfig.targetHost", Operation: model.AuditChangeUpdate, After: *req.TargetHost})
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, &resourceID, "resource.probe_config.upserted", changes); err != nil {
		return model.ResourceProbeConfig{}, err
	}

	cfg, err := scanResourceProbeConfig(tx.QueryRowContext(ctx, `
		select pc.resource_id, r.resource_type, r.name, r.environment_id,
		       pc.protocol, pc.port, pc.path, pc.expected_status, pc.tls_server_name, pc.target_host,
		       pc.enabled, pc.updated_by, pc.created_at, pc.updated_at
		from resource_probe_configs pc
		join resources r on r.id = pc.resource_id
		where pc.resource_id = ?
	`, resourceID))
	if err != nil {
		return model.ResourceProbeConfig{}, fmt.Errorf("reload resource probe config: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return model.ResourceProbeConfig{}, fmt.Errorf("commit upsert probe config tx: %w", err)
	}
	return cfg, nil
}

// DeleteProbeConfigWithAudit deletes a resource's probe config and records an
// atomic operational audit entry.
func (r *ProbeConfigRepository) DeleteProbeConfigWithAudit(ctx context.Context, actorUserID, resourceID uint64) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete probe config tx: %w", err)
	}
	defer tx.Rollback()

	var exists int
	if err := tx.QueryRowContext(ctx, `select 1 from resources where id = ? for update`, resourceID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrResourceNotFound
		}
		return fmt.Errorf("lock resource for probe config delete: %w", err)
	}

	res, err := tx.ExecContext(ctx, `delete from resource_probe_configs where resource_id = ?`, resourceID)
	if err != nil {
		return fmt.Errorf("delete resource probe config: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete resource probe config rows affected: %w", err)
	}
	if affected == 0 {
		return service.ErrProbeConfigNotFound
	}

	changes := []model.AuditChange{
		{Field: "probeConfig.resourceId", Operation: model.AuditChangeRemove, Before: resourceID},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, &resourceID, "resource.probe_config.deleted", changes); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete probe config tx: %w", err)
	}
	return nil
}

func scanResourceProbeConfig(s interface{ Scan(...any) error }) (model.ResourceProbeConfig, error) {
	var (
		cfg            model.ResourceProbeConfig
		resourceType   string
		protocol       string
		port           sql.NullInt64
		path           sql.NullString
		expectedStatus sql.NullInt64
		tlsServerName  sql.NullString
		targetHost     sql.NullString
		enabled        int
		updatedBy      sql.NullInt64
	)
	if err := s.Scan(
		&cfg.ResourceID, &resourceType, &cfg.ResourceName, &cfg.EnvironmentID,
		&protocol, &port, &path, &expectedStatus, &tlsServerName, &targetHost,
		&enabled, &updatedBy, &cfg.CreatedAt, &cfg.UpdatedAt,
	); err != nil {
		return model.ResourceProbeConfig{}, err
	}
	cfg.ResourceType = model.ResourceType(resourceType)
	cfg.Protocol = model.ProbeProtocol(protocol)
	cfg.Enabled = enabled != 0
	if port.Valid {
		v := int(port.Int64)
		cfg.Port = &v
	}
	if path.Valid {
		v := path.String
		cfg.Path = &v
	}
	if expectedStatus.Valid {
		v := int(expectedStatus.Int64)
		cfg.ExpectedStatus = &v
	}
	if tlsServerName.Valid {
		v := tlsServerName.String
		cfg.TLSServerName = &v
	}
	if targetHost.Valid {
		v := targetHost.String
		cfg.TargetHost = &v
	}
	if updatedBy.Valid && updatedBy.Int64 > 0 {
		v := uint64(updatedBy.Int64)
		cfg.UpdatedBy = &v
	}
	cfg.CreatedAt = cfg.CreatedAt.UTC()
	cfg.UpdatedAt = cfg.UpdatedAt.UTC()
	return cfg, nil
}
