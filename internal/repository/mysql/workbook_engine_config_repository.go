package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const (
	workbookEngineConfigCreatedEvent = "workbook_engine.config_created"
	workbookEngineConfigUpdatedEvent = "workbook_engine.config_updated"
	workbookEngineConfigDeletedEvent = "workbook_engine.config_deleted"
)

// WorkbookEngineConfigRepository persists DB-managed ClickHouse, Redis, and
// MongoDB governed workbook target configurations alongside atomic audit rows.
type WorkbookEngineConfigRepository struct {
	db *sql.DB
}

// NewWorkbookEngineConfigRepository constructs a MySQL-backed repository for
// workbook_engine_configs.
func NewWorkbookEngineConfigRepository(db *sql.DB) *WorkbookEngineConfigRepository {
	return &WorkbookEngineConfigRepository{db: db}
}

const selectWorkbookEngineConfigSQL = `
	select
		w.resource_id,
		r.name,
		e.name,
		e.slug,
		e.tier,
		r.archived_at is not null,
		w.engine,
		w.credential_ref,
		w.environment_policy,
		w.enabled,
		w.version,
		w.config_json,
		w.updated_by_user_id,
		w.created_at,
		w.updated_at
	from workbook_engine_configs w
	join resources r on r.id = w.resource_id
	join environments e on e.id = r.environment_id
`

// ListWorkbookEngineConfigs returns all DB-managed workbook engine configs
// ordered by resource_id.
func (r *WorkbookEngineConfigRepository) ListWorkbookEngineConfigs(ctx context.Context) ([]model.WorkbookEngineConfig, error) {
	if r == nil || r.db == nil {
		return []model.WorkbookEngineConfig{}, nil
	}
	rows, err := r.db.QueryContext(ctx, selectWorkbookEngineConfigSQL+` order by w.resource_id asc`)
	if err != nil {
		return nil, fmt.Errorf("list workbook engine configs: %w", err)
	}
	defer rows.Close()

	items := make([]model.WorkbookEngineConfig, 0)
	for rows.Next() {
		item, err := scanWorkbookEngineConfig(rows)
		if err != nil {
			return nil, fmt.Errorf("scan workbook engine config: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate workbook engine configs: %w", err)
	}
	return items, nil
}

// GetWorkbookEngineConfig fetches one DB-managed workbook engine config by resource ID.
func (r *WorkbookEngineConfigRepository) GetWorkbookEngineConfig(ctx context.Context, resourceID uint64) (model.WorkbookEngineConfig, error) {
	if r == nil || r.db == nil {
		return model.WorkbookEngineConfig{}, service.ErrWorkbookEngineConfigNotFound
	}
	row := r.db.QueryRowContext(ctx, selectWorkbookEngineConfigSQL+` where w.resource_id = ?`, resourceID)
	item, err := scanWorkbookEngineConfig(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.WorkbookEngineConfig{}, service.ErrWorkbookEngineConfigNotFound
		}
		return model.WorkbookEngineConfig{}, fmt.Errorf("get workbook engine config: %w", err)
	}
	return item, nil
}

// ListWorkbookEngineConfigsByEngine lists ALL DB-managed configs for one
// workbook engine (including disabled, policy-blocked, and archived rows) so
// runtime engines can enforce revocation overrides without ever falling back to
// file approvals for a DB-managed resource_id.
func (r *WorkbookEngineConfigRepository) ListWorkbookEngineConfigsByEngine(ctx context.Context, engine model.WorkbookEngineType) ([]model.WorkbookEngineConfig, error) {
	if r == nil || r.db == nil {
		return nil, nil
	}
	if err := engine.Validate(); err != nil {
		return nil, err
	}
	rows, err := r.db.QueryContext(ctx, selectWorkbookEngineConfigSQL+`
		where w.engine = ?
		order by w.resource_id asc
	`, string(engine))
	if err != nil {
		return nil, fmt.Errorf("list workbook engine configs by engine: %w", err)
	}
	defer rows.Close()

	items := make([]model.WorkbookEngineConfig, 0)
	for rows.Next() {
		item, err := scanWorkbookEngineConfig(rows)
		if err != nil {
			return nil, fmt.Errorf("scan workbook engine config by engine: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate workbook engine configs by engine: %w", err)
	}
	return items, nil
}

// ListEnabledWorkbookEngineConfigsByEngine lists enabled DB-managed configs for
// one workbook engine on non-archived database_instance resources.
func (r *WorkbookEngineConfigRepository) ListEnabledWorkbookEngineConfigsByEngine(ctx context.Context, engine model.WorkbookEngineType) ([]model.WorkbookEngineConfig, error) {
	if r == nil || r.db == nil {
		return nil, nil
	}
	if err := engine.Validate(); err != nil {
		return nil, err
	}
	rows, err := r.db.QueryContext(ctx, selectWorkbookEngineConfigSQL+`
		where w.engine = ?
		  and w.enabled = 1
		  and r.archived_at is null
		  and r.resource_type = 'database_instance'
		order by w.resource_id asc
	`, string(engine))
	if err != nil {
		return nil, fmt.Errorf("list enabled workbook engine configs: %w", err)
	}
	defer rows.Close()

	items := make([]model.WorkbookEngineConfig, 0)
	for rows.Next() {
		item, err := scanWorkbookEngineConfig(rows)
		if err != nil {
			return nil, fmt.Errorf("scan enabled workbook engine config: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate enabled workbook engine configs: %w", err)
	}
	return items, nil
}

// UpsertWorkbookEngineConfigWithAudit atomically creates or updates a DB-managed
// workbook engine config and writes its metadata-only audit event in the same
// database transaction. If the audit write fails, the config change rolls back.
func (r *WorkbookEngineConfigRepository) UpsertWorkbookEngineConfigWithAudit(
	ctx context.Context,
	rec model.WorkbookEngineConfig,
	actorUserID uint64,
) (model.WorkbookEngineConfig, bool, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.WorkbookEngineConfig{}, false, fmt.Errorf("begin upsert workbook engine config tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		prevEngine  string
		prevCredRef string
		prevPolicy  string
		prevEnabled bool
		prevVersion uint64
	)
	lockErr := tx.QueryRowContext(ctx, `
		select engine, credential_ref, environment_policy, enabled, version
		from workbook_engine_configs
		where resource_id = ?
		for update
	`, rec.ResourceID).Scan(&prevEngine, &prevCredRef, &prevPolicy, &prevEnabled, &prevVersion)

	var (
		created   bool
		eventType string
		changes   []model.AuditChange
	)
	switch {
	case errors.Is(lockErr, sql.ErrNoRows):
		created = true
		if _, err := tx.ExecContext(ctx, `
			insert into workbook_engine_configs (
				resource_id, engine, credential_ref, environment_policy, enabled, version, config_json, updated_by_user_id
			) values (?, ?, ?, ?, ?, 1, ?, ?)
		`, rec.ResourceID, string(rec.Engine), rec.CredentialRef, string(rec.EnvironmentPolicy), rec.Enabled, string(rec.Config), nullableActorID(actorUserID)); err != nil {
			if isMySQLDuplicateKey(err) {
				return model.WorkbookEngineConfig{}, false, fmt.Errorf("%w: workbook engine config was concurrently created", service.ErrConflict)
			}
			return model.WorkbookEngineConfig{}, false, fmt.Errorf("insert workbook engine config: %w", err)
		}
		eventType = workbookEngineConfigCreatedEvent
		changes = []model.AuditChange{
			{Field: "engine", Operation: model.AuditChangeAdd, After: string(rec.Engine)},
			{Field: "credentialRef", Operation: model.AuditChangeAdd, After: rec.CredentialRef},
			{Field: "environmentPolicy", Operation: model.AuditChangeAdd, After: string(rec.EnvironmentPolicy)},
			{Field: "enabled", Operation: model.AuditChangeAdd, After: rec.Enabled},
			{Field: "version", Operation: model.AuditChangeAdd, After: uint64(1)},
		}
	case lockErr == nil:
		created = false
		if _, err := tx.ExecContext(ctx, `
			update workbook_engine_configs
			set engine = ?, credential_ref = ?, environment_policy = ?, enabled = ?, version = version + 1, config_json = ?, updated_by_user_id = ?
			where resource_id = ?
		`, string(rec.Engine), rec.CredentialRef, string(rec.EnvironmentPolicy), rec.Enabled, string(rec.Config), nullableActorID(actorUserID), rec.ResourceID); err != nil {
			return model.WorkbookEngineConfig{}, false, fmt.Errorf("update workbook engine config: %w", err)
		}
		eventType = workbookEngineConfigUpdatedEvent
		changes = []model.AuditChange{
			{Field: "engine", Operation: model.AuditChangeUpdate, Before: prevEngine, After: string(rec.Engine)},
			{Field: "credentialRef", Operation: model.AuditChangeUpdate, Before: prevCredRef, After: rec.CredentialRef},
			{Field: "environmentPolicy", Operation: model.AuditChangeUpdate, Before: prevPolicy, After: string(rec.EnvironmentPolicy)},
			{Field: "enabled", Operation: model.AuditChangeUpdate, Before: prevEnabled, After: rec.Enabled},
			{Field: "version", Operation: model.AuditChangeUpdate, Before: prevVersion, After: prevVersion + 1},
		}
	default:
		return model.WorkbookEngineConfig{}, false, fmt.Errorf("lock workbook engine config: %w", lockErr)
	}

	if err := insertWorkbookEngineAuditTx(ctx, tx, actorUserID, rec.ResourceID, eventType, changes); err != nil {
		return model.WorkbookEngineConfig{}, false, err
	}

	row := tx.QueryRowContext(ctx, selectWorkbookEngineConfigSQL+` where w.resource_id = ?`, rec.ResourceID)
	saved, err := scanWorkbookEngineConfig(row)
	if err != nil {
		return model.WorkbookEngineConfig{}, false, fmt.Errorf("read upserted workbook engine config: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return model.WorkbookEngineConfig{}, false, fmt.Errorf("commit upsert workbook engine config tx: %w", err)
	}
	return saved, created, nil
}

// DeleteWorkbookEngineConfigWithAudit atomically deletes a DB-managed workbook
// engine config and writes its metadata-only audit event in the same transaction.
func (r *WorkbookEngineConfigRepository) DeleteWorkbookEngineConfigWithAudit(
	ctx context.Context,
	resourceID uint64,
	actorUserID uint64,
) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete workbook engine config tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		prevEngine  string
		prevCredRef string
		prevPolicy  string
		prevEnabled bool
	)
	err = tx.QueryRowContext(ctx, `
		select engine, credential_ref, environment_policy, enabled
		from workbook_engine_configs
		where resource_id = ?
		for update
	`, resourceID).Scan(&prevEngine, &prevCredRef, &prevPolicy, &prevEnabled)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrWorkbookEngineConfigNotFound
		}
		return fmt.Errorf("lock workbook engine config for delete: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `delete from workbook_engine_configs where resource_id = ?`, resourceID); err != nil {
		return fmt.Errorf("delete workbook engine config: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "engine", Operation: model.AuditChangeRemove, Before: prevEngine},
		{Field: "credentialRef", Operation: model.AuditChangeRemove, Before: prevCredRef},
		{Field: "environmentPolicy", Operation: model.AuditChangeRemove, Before: prevPolicy},
		{Field: "enabled", Operation: model.AuditChangeRemove, Before: prevEnabled},
	}
	if err := insertWorkbookEngineAuditTx(ctx, tx, actorUserID, resourceID, workbookEngineConfigDeletedEvent, changes); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete workbook engine config tx: %w", err)
	}
	return nil
}

func insertWorkbookEngineAuditTx(ctx context.Context, tx *sql.Tx, actorUserID, targetResourceID uint64, eventType string, changes []model.AuditChange) error {
	var encoded any
	if len(changes) > 0 {
		raw, err := json.Marshal(changes)
		if err != nil {
			return fmt.Errorf("marshal workbook engine audit changes: %w", err)
		}
		encoded = string(raw)
	}
	_, err := tx.ExecContext(ctx, `
		insert into audit_events (actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result, changes, created_at)
		values (?, null, ?, ?, 'succeeded', ?, utc_timestamp())
	`, nullableActorID(actorUserID), targetResourceID, eventType, encoded)
	if err != nil {
		return fmt.Errorf("insert %s audit event: %w", eventType, err)
	}
	return nil
}

func nullableActorID(id uint64) any {
	if id == 0 {
		return nil
	}
	return id
}

type workbookEngineRowScanner interface {
	Scan(dest ...any) error
}

func scanWorkbookEngineConfig(s workbookEngineRowScanner) (model.WorkbookEngineConfig, error) {
	var (
		item      model.WorkbookEngineConfig
		engine    string
		policy    string
		rawConfig string
		updatedBy sql.NullInt64
	)
	if err := s.Scan(
		&item.ResourceID,
		&item.ResourceName,
		&item.EnvironmentName,
		&item.EnvironmentSlug,
		&item.EnvironmentTier,
		&item.ResourceArchived,
		&engine,
		&item.CredentialRef,
		&policy,
		&item.Enabled,
		&item.Version,
		&rawConfig,
		&updatedBy,
		&item.CreatedAt,
		&item.UpdatedAt,
	); err != nil {
		return model.WorkbookEngineConfig{}, err
	}
	item.Engine = model.WorkbookEngineType(engine)
	item.EnvironmentPolicy = model.QueryEnvironmentPolicy(policy)
	item.Config = json.RawMessage(rawConfig)
	if updatedBy.Valid && updatedBy.Int64 > 0 {
		uid := uint64(updatedBy.Int64)
		item.UpdatedByUserID = &uid
	}
	item.CreatedAt = item.CreatedAt.UTC()
	item.UpdatedAt = item.UpdatedAt.UTC()
	return item, nil
}
