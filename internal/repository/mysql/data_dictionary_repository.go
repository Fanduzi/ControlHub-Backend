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
	"github.com/fan/controlhub/internal/service"
)

// DataDictionaryRepository persists team-shared schema business notes and
// personal operator favorite tables on live MySQL with live AccessScope
// enforcement at every query boundary.
type DataDictionaryRepository struct {
	db *sql.DB
}

// NewDataDictionaryRepository constructs a MySQL-backed DataDictionaryRepository.
func NewDataDictionaryRepository(db *sql.DB) *DataDictionaryRepository {
	return &DataDictionaryRepository{db: db}
}

type scopedResourceMeta struct {
	displayName string
	engine      string
	environment string
}

func verifyScopedDatabaseResource(ctx context.Context, tx *sql.Tx, resourceID uint64) (scopedResourceMeta, error) {
	query := `
		SELECT r.display_name,
		       COALESCE(NULLIF(LOWER(p.engine), ''), NULLIF(LOWER(r.resource_subtype), ''), '') AS engine,
		       COALESCE(e.name, '') AS env_name
		FROM resources r
		LEFT JOIN resource_profiles_database_instance p ON p.resource_id = r.id
		LEFT JOIN environments e ON e.id = r.environment_id
		WHERE r.id = ?
		  AND r.resource_type = 'database_instance'
		  AND r.archived_at IS NULL
	`
	args := []any{resourceID}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	var meta scopedResourceMeta
	err := tx.QueryRowContext(ctx, query, args...).Scan(&meta.displayName, &meta.engine, &meta.environment)
	if errors.Is(err, sql.ErrNoRows) {
		return scopedResourceMeta{}, service.ErrDataDictionaryResourceNotFound
	}
	if err != nil {
		return scopedResourceMeta{}, fmt.Errorf("verify database resource %d: %w", resourceID, err)
	}
	return meta, nil
}

// ListNotes returns team business notes filtered by caller's live AccessScope.
func (r *DataDictionaryRepository) ListNotes(ctx context.Context, filter model.SchemaCatalogNoteFilter) ([]model.SchemaCatalogNote, error) {
	if r == nil || r.db == nil {
		return []model.SchemaCatalogNote{}, nil
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = model.SchemaCatalogNotesListLimit
	}
	query := `
		SELECT n.id, n.resource_id, r.display_name,
		       COALESCE(NULLIF(LOWER(p.engine), ''), NULLIF(LOWER(r.resource_subtype), ''), '') AS engine,
		       COALESCE(e.name, '') AS env_name,
		       n.database_name, n.schema_name, n.table_name, n.column_name,
		       n.business_note, n.tags_json, n.updated_by_user_id,
		       COALESCE(u.display_name, '') AS updated_by_name,
		       n.created_at, n.updated_at
		FROM schema_catalog_notes n
		JOIN resources r ON r.id = n.resource_id
		LEFT JOIN resource_profiles_database_instance p ON p.resource_id = r.id
		LEFT JOIN environments e ON e.id = r.environment_id
		LEFT JOIN users u ON u.id = n.updated_by_user_id
		WHERE r.resource_type = 'database_instance'
		  AND r.archived_at IS NULL
	`
	args := make([]any, 0, 8)
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	if filter.ResourceID > 0 {
		query += " AND n.resource_id = ?"
		args = append(args, filter.ResourceID)
	}
	if filter.Database != "" {
		query += " AND n.database_name = ?"
		args = append(args, filter.Database)
	}
	if filter.Schema != "" {
		query += " AND n.schema_name = ?"
		args = append(args, filter.Schema)
	}
	if filter.Table != "" {
		query += " AND n.table_name = ?"
		args = append(args, filter.Table)
	}
	if filter.Query != "" {
		pattern := "%" + escapeLike(strings.ToLower(filter.Query)) + "%"
		query += ` AND (
			LOWER(n.table_name) LIKE LOWER(?) ESCAPE '\\'
			OR LOWER(n.column_name) LIKE LOWER(?) ESCAPE '\\'
			OR LOWER(n.business_note) LIKE LOWER(?) ESCAPE '\\'
			OR EXISTS (
				SELECT 1
				FROM JSON_TABLE(n.tags_json, '$[*]' COLUMNS (tag VARCHAR(128) PATH '$')) jt
				WHERE LOWER(jt.tag) LIKE LOWER(?) ESCAPE '\\'
			)
		)`
		args = append(args, pattern, pattern, pattern, pattern)
	}
	query += " ORDER BY n.updated_at DESC, n.id DESC LIMIT ?"
	args = append(args, limit)

	return r.scanNotesQuery(ctx, query, args...)
}

// SearchScopedNotes searches team business notes across the eligible
// non-production SQL database targets visible under the caller's live
// AccessScope and optional environmentId.
func (r *DataDictionaryRepository) SearchScopedNotes(ctx context.Context, environmentID uint64, targetIDs []uint64, q string, limit int) ([]model.SchemaCatalogNote, error) {
	if r == nil || r.db == nil || len(targetIDs) == 0 {
		return []model.SchemaCatalogNote{}, nil
	}
	q = strings.TrimSpace(q)
	if q == "" {
		return []model.SchemaCatalogNote{}, nil
	}
	if limit <= 0 || limit > model.SchemaCatalogNotesListLimit {
		limit = model.SchemaCatalogNotesListLimit
	}
	pattern := "%" + escapeLike(strings.ToLower(q)) + "%"
	query := `
		SELECT n.id, n.resource_id, r.display_name,
		       COALESCE(NULLIF(LOWER(p.engine), ''), NULLIF(LOWER(r.resource_subtype), ''), '') AS engine,
		       COALESCE(e.name, '') AS env_name,
		       n.database_name, n.schema_name, n.table_name, n.column_name,
		       n.business_note, n.tags_json, n.updated_by_user_id,
		       COALESCE(u.display_name, '') AS updated_by_name,
		       n.created_at, n.updated_at
		FROM schema_catalog_notes n
		JOIN resources r ON r.id = n.resource_id
		LEFT JOIN resource_profiles_database_instance p ON p.resource_id = r.id
		LEFT JOIN environments e ON e.id = r.environment_id
		LEFT JOIN users u ON u.id = n.updated_by_user_id
		WHERE r.resource_type = 'database_instance'
		  AND r.archived_at IS NULL
		  AND e.tier IN ('staging', 'development', 'test')
		  AND COALESCE(NULLIF(LOWER(p.engine), ''), NULLIF(LOWER(r.resource_subtype), ''), '') IN ('mysql', 'tidb', 'postgresql')
		  AND n.resource_id IN (` + buildInClause(len(targetIDs)) + `)
		  AND (
			LOWER(n.business_note) LIKE LOWER(?) ESCAPE '\\'
			OR EXISTS (
				SELECT 1
				FROM JSON_TABLE(n.tags_json, '$[*]' COLUMNS (tag VARCHAR(128) PATH '$')) jt
				WHERE LOWER(jt.tag) LIKE LOWER(?) ESCAPE '\\'
			)
			OR LOWER(n.table_name) LIKE LOWER(?) ESCAPE '\\'
			OR LOWER(n.column_name) LIKE LOWER(?) ESCAPE '\\'
		  )
	`
	args := make([]any, 0, len(targetIDs)+8)
	for _, id := range targetIDs {
		args = append(args, id)
	}
	args = append(args, pattern, pattern, pattern, pattern)
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	if environmentID > 0 {
		query += " AND r.environment_id = ?"
		args = append(args, environmentID)
	}
	query += " ORDER BY n.updated_at DESC, n.id DESC LIMIT ?"
	args = append(args, limit)

	return r.scanNotesQuery(ctx, query, args...)
}

// ListNotesForTargets fetches team notes for a bounded set of target resource IDs
// visible under the caller's live AccessScope.
func (r *DataDictionaryRepository) ListNotesForTargets(ctx context.Context, targetIDs []uint64) ([]model.SchemaCatalogNote, error) {
	if r == nil || r.db == nil || len(targetIDs) == 0 {
		return []model.SchemaCatalogNote{}, nil
	}
	query := `
		SELECT n.id, n.resource_id, r.display_name,
		       COALESCE(NULLIF(LOWER(p.engine), ''), NULLIF(LOWER(r.resource_subtype), ''), '') AS engine,
		       COALESCE(e.name, '') AS env_name,
		       n.database_name, n.schema_name, n.table_name, n.column_name,
		       n.business_note, n.tags_json, n.updated_by_user_id,
		       COALESCE(u.display_name, '') AS updated_by_name,
		       n.created_at, n.updated_at
		FROM schema_catalog_notes n
		JOIN resources r ON r.id = n.resource_id
		LEFT JOIN resource_profiles_database_instance p ON p.resource_id = r.id
		LEFT JOIN environments e ON e.id = r.environment_id
		LEFT JOIN users u ON u.id = n.updated_by_user_id
		WHERE r.resource_type = 'database_instance'
		  AND r.archived_at IS NULL
		  AND n.resource_id IN (` + buildInClause(len(targetIDs)) + `)
	`
	args := make([]any, 0, len(targetIDs)+4)
	for _, id := range targetIDs {
		args = append(args, id)
	}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " ORDER BY n.resource_id ASC, n.database_name ASC, n.schema_name ASC, n.table_name ASC, n.column_name ASC LIMIT 2000"
	return r.scanNotesQuery(ctx, query, args...)
}

const noteScopeBatchTableSize = 50

// ListColumnNotesByScope fetches all team column-level business notes for the
// bounded set of scanned tables within one exact (targetResourceID, database,
// schema) scope visible under live AccessScope. Tables are queried in IN(...)
// batches of 50 without any arbitrary row cap so scopes with >2,000 notes are
// never silently truncated.
func (r *DataDictionaryRepository) ListColumnNotesByScope(
	ctx context.Context,
	targetResourceID uint64,
	database, schema string,
	tableNames []string,
) ([]model.SchemaCatalogNote, error) {
	if r == nil || r.db == nil || targetResourceID == 0 || database == "" || len(tableNames) == 0 {
		return []model.SchemaCatalogNote{}, nil
	}
	seen := make(map[string]struct{}, len(tableNames))
	uniqueTables := make([]string, 0, len(tableNames))
	for _, tbl := range tableNames {
		if tbl == "" {
			continue
		}
		if _, dup := seen[tbl]; dup {
			continue
		}
		seen[tbl] = struct{}{}
		uniqueTables = append(uniqueTables, tbl)
	}
	if len(uniqueTables) == 0 {
		return []model.SchemaCatalogNote{}, nil
	}

	pred, predArgs, restricted := accessScopePredicate(ctx, "r")
	out := make([]model.SchemaCatalogNote, 0)
	for start := 0; start < len(uniqueTables); start += noteScopeBatchTableSize {
		end := start + noteScopeBatchTableSize
		if end > len(uniqueTables) {
			end = len(uniqueTables)
		}
		chunk := uniqueTables[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]

		query := `
			SELECT n.id, n.resource_id, r.display_name,
			       COALESCE(NULLIF(LOWER(p.engine), ''), NULLIF(LOWER(r.resource_subtype), ''), '') AS engine,
			       COALESCE(e.name, '') AS env_name,
			       n.database_name, n.schema_name, n.table_name, n.column_name,
			       n.business_note, n.tags_json, n.updated_by_user_id,
			       COALESCE(u.display_name, '') AS updated_by_name,
			       n.created_at, n.updated_at
			FROM schema_catalog_notes n
			JOIN resources r ON r.id = n.resource_id
			LEFT JOIN resource_profiles_database_instance p ON p.resource_id = r.id
			LEFT JOIN environments e ON e.id = r.environment_id
			LEFT JOIN users u ON u.id = n.updated_by_user_id
			WHERE r.resource_type = 'database_instance'
			  AND r.archived_at IS NULL
			  AND n.resource_id = ?
			  AND n.database_name = ?
			  AND n.schema_name = ?
			  AND n.table_name IN (` + placeholders + `)
			  AND n.column_name <> ''
		`
		args := make([]any, 0, 3+len(chunk)+len(predArgs))
		args = append(args, targetResourceID, database, schema)
		for _, tbl := range chunk {
			args = append(args, tbl)
		}
		if restricted {
			query += " AND (" + pred + ")"
			args = append(args, predArgs...)
		}
		query += " ORDER BY n.table_name ASC, n.column_name ASC"

		batch, err := r.scanNotesQuery(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		out = append(out, batch...)
	}
	return out, nil
}

func (r *DataDictionaryRepository) scanNotesQuery(ctx context.Context, query string, args ...any) ([]model.SchemaCatalogNote, error) {
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list schema catalog notes: %w", err)
	}
	defer rows.Close()

	items := make([]model.SchemaCatalogNote, 0)
	for rows.Next() {
		var (
			note      model.SchemaCatalogNote
			tagsRaw   []byte
			updatedBy sql.Null[uint64]
		)
		if scanErr := rows.Scan(
			&note.ID,
			&note.ResourceID,
			&note.ResourceDisplayName,
			&note.Engine,
			&note.Environment,
			&note.Database,
			&note.Schema,
			&note.Table,
			&note.Column,
			&note.BusinessNote,
			&tagsRaw,
			&updatedBy,
			&note.UpdatedByName,
			&note.CreatedAt,
			&note.UpdatedAt,
		); scanErr != nil {
			return nil, fmt.Errorf("scan schema catalog note: %w", scanErr)
		}
		note.Tags = decodeTagsJSON(tagsRaw)
		if updatedBy.Valid {
			v := updatedBy.V
			note.UpdatedByUserID = &v
		}
		note.CreatedAt = note.CreatedAt.UTC()
		note.UpdatedAt = note.UpdatedAt.UTC()
		items = append(items, note)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate schema catalog notes: %w", err)
	}
	return items, nil
}

// UpsertNoteWithAudit atomically upserts one team business note on
// (resource_id, database_name, schema_name, table_name, column_name) and
// writes a schema_catalog.note.upserted audit event.
func (r *DataDictionaryRepository) UpsertNoteWithAudit(
	ctx context.Context,
	actorUserID uint64,
	req model.SchemaCatalogNoteUpsertRequest,
) (model.SchemaCatalogNote, error) {
	if r == nil || r.db == nil {
		return model.SchemaCatalogNote{}, errors.New("data dictionary repository db is nil")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.SchemaCatalogNote{}, fmt.Errorf("begin upsert note tx: %w", err)
	}
	defer tx.Rollback()

	meta, err := verifyScopedDatabaseResource(ctx, tx, req.ResourceID)
	if err != nil {
		return model.SchemaCatalogNote{}, err
	}

	tags := req.Tags
	if tags == nil {
		tags = []string{}
	}
	tagsBytes, err := json.Marshal(tags)
	if err != nil {
		return model.SchemaCatalogNote{}, fmt.Errorf("marshal note tags: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO schema_catalog_notes (
			resource_id, database_name, schema_name, table_name, column_name,
			business_note, tags_json, updated_by_user_id, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP(3), CURRENT_TIMESTAMP(3))
		ON DUPLICATE KEY UPDATE
			business_note = VALUES(business_note),
			tags_json = VALUES(tags_json),
			updated_by_user_id = VALUES(updated_by_user_id),
			updated_at = CURRENT_TIMESTAMP(3)
	`, req.ResourceID, req.Database, req.Schema, req.Table, req.Column, req.BusinessNote, string(tagsBytes), nullableActorID(actorUserID)); err != nil {
		return model.SchemaCatalogNote{}, fmt.Errorf("upsert schema catalog note: %w", err)
	}

	var (
		note      model.SchemaCatalogNote
		storedTag []byte
		updatedBy sql.Null[uint64]
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT n.id, n.resource_id, n.database_name, n.schema_name, n.table_name, n.column_name,
		       n.business_note, n.tags_json, n.updated_by_user_id,
		       COALESCE(u.display_name, '') AS updated_by_name,
		       n.created_at, n.updated_at
		FROM schema_catalog_notes n
		LEFT JOIN users u ON u.id = n.updated_by_user_id
		WHERE n.resource_id = ?
		  AND n.database_name = ?
		  AND n.schema_name = ?
		  AND n.table_name = ?
		  AND n.column_name = ?
	`, req.ResourceID, req.Database, req.Schema, req.Table, req.Column).Scan(
		&note.ID,
		&note.ResourceID,
		&note.Database,
		&note.Schema,
		&note.Table,
		&note.Column,
		&note.BusinessNote,
		&storedTag,
		&updatedBy,
		&note.UpdatedByName,
		&note.CreatedAt,
		&note.UpdatedAt,
	); err != nil {
		return model.SchemaCatalogNote{}, fmt.Errorf("reload upserted schema catalog note: %w", err)
	}
	note.ResourceDisplayName = meta.displayName
	note.Engine = meta.engine
	note.Environment = meta.environment
	note.Tags = decodeTagsJSON(storedTag)
	if updatedBy.Valid {
		v := updatedBy.V
		note.UpdatedByUserID = &v
	}
	note.CreatedAt = note.CreatedAt.UTC()
	note.UpdatedAt = note.UpdatedAt.UTC()

	changes := []model.AuditChange{
		{
			Field:     "schemaCatalogNote",
			Operation: model.AuditChangeUpdate,
			After: map[string]any{
				"noteId":   note.ID,
				"database": note.Database,
				"schema":   note.Schema,
				"table":    note.Table,
				"column":   note.Column,
				"tags":     note.Tags,
			},
		},
	}
	encodedChanges, err := json.Marshal(changes)
	if err != nil {
		return model.SchemaCatalogNote{}, fmt.Errorf("marshal note upsert audit changes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO audit_events (actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result, changes, created_at)
		VALUES (?, NULL, ?, 'schema_catalog.note.upserted', 'succeeded', ?, UTC_TIMESTAMP())
	`, nullableActorID(actorUserID), req.ResourceID, string(encodedChanges)); err != nil {
		return model.SchemaCatalogNote{}, fmt.Errorf("insert schema_catalog.note.upserted audit event: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return model.SchemaCatalogNote{}, fmt.Errorf("commit upsert note tx: %w", err)
	}
	return note, nil
}

// DeleteNoteWithAudit atomically deletes one team business note (after verifying
// live AccessScope on its owning resource) and emits schema_catalog.note.deleted.
func (r *DataDictionaryRepository) DeleteNoteWithAudit(ctx context.Context, actorUserID uint64, noteID uint64) error {
	if r == nil || r.db == nil {
		return errors.New("data dictionary repository db is nil")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete note tx: %w", err)
	}
	defer tx.Rollback()

	query := `
		SELECT n.id, n.resource_id, n.database_name, n.schema_name, n.table_name, n.column_name
		FROM schema_catalog_notes n
		JOIN resources r ON r.id = n.resource_id
		WHERE n.id = ?
		  AND r.resource_type = 'database_instance'
		  AND r.archived_at IS NULL
	`
	args := []any{noteID}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " FOR UPDATE"

	var (
		id, resourceID                 uint64
		dbName, schemaName, tbl, colNm string
	)
	err = tx.QueryRowContext(ctx, query, args...).Scan(&id, &resourceID, &dbName, &schemaName, &tbl, &colNm)
	if errors.Is(err, sql.ErrNoRows) {
		return service.ErrDataDictionaryNoteNotFound
	}
	if err != nil {
		return fmt.Errorf("lock schema catalog note %d: %w", noteID, err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM schema_catalog_notes WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete schema catalog note %d: %w", id, err)
	}

	changes := []model.AuditChange{
		{
			Field:     "schemaCatalogNote",
			Operation: model.AuditChangeRemove,
			Before: map[string]any{
				"noteId":   id,
				"database": dbName,
				"schema":   schemaName,
				"table":    tbl,
				"column":   colNm,
			},
		},
	}
	encodedChanges, err := json.Marshal(changes)
	if err != nil {
		return fmt.Errorf("marshal note delete audit changes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO audit_events (actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result, changes, created_at)
		VALUES (?, NULL, ?, 'schema_catalog.note.deleted', 'succeeded', ?, UTC_TIMESTAMP())
	`, nullableActorID(actorUserID), resourceID, string(encodedChanges)); err != nil {
		return fmt.Errorf("insert schema_catalog.note.deleted audit event: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete note tx: %w", err)
	}
	return nil
}

// ListFavorites returns caller's personal favorite tables filtered by live AccessScope.
func (r *DataDictionaryRepository) ListFavorites(ctx context.Context, userID uint64, limit int) ([]model.FavoriteTable, error) {
	if r == nil || r.db == nil || userID == 0 {
		return []model.FavoriteTable{}, nil
	}
	if limit <= 0 || limit > model.FavoriteTablesMaxPerUser {
		limit = model.FavoriteTablesMaxPerUser
	}
	query := `
		SELECT f.resource_id, r.display_name,
		       COALESCE(NULLIF(LOWER(p.engine), ''), NULLIF(LOWER(r.resource_subtype), ''), '') AS engine,
		       COALESCE(e.name, '') AS env_name,
		       f.database_name, f.schema_name, f.table_name, f.created_at
		FROM user_favorite_tables f
		JOIN resources r ON r.id = f.resource_id
		LEFT JOIN resource_profiles_database_instance p ON p.resource_id = r.id
		LEFT JOIN environments e ON e.id = r.environment_id
		WHERE f.user_id = ?
		  AND r.resource_type = 'database_instance'
		  AND r.archived_at IS NULL
	`
	args := []any{userID}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " ORDER BY f.created_at DESC, f.resource_id ASC, f.database_name ASC, f.schema_name ASC, f.table_name ASC LIMIT ?"
	args = append(args, limit)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list user favorite tables: %w", err)
	}
	defer rows.Close()

	items := make([]model.FavoriteTable, 0)
	for rows.Next() {
		var fav model.FavoriteTable
		if scanErr := rows.Scan(
			&fav.ResourceID,
			&fav.ResourceDisplayName,
			&fav.Engine,
			&fav.Environment,
			&fav.Database,
			&fav.Schema,
			&fav.Table,
			&fav.CreatedAt,
		); scanErr != nil {
			return nil, fmt.Errorf("scan user favorite table: %w", scanErr)
		}
		fav.CreatedAt = fav.CreatedAt.UTC()
		items = append(items, fav)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate user favorite tables: %w", err)
	}
	return items, nil
}

// ListFavoriteTableKeysForUser returns a lookup map of caller's visible starred tables.
func (r *DataDictionaryRepository) ListFavoriteTableKeysForUser(ctx context.Context, userID uint64) (map[model.TableIdentityKey]bool, error) {
	items, err := r.ListFavorites(ctx, userID, model.FavoriteTablesMaxPerUser)
	if err != nil {
		return nil, err
	}
	out := make(map[model.TableIdentityKey]bool, len(items))
	for _, it := range items {
		out[model.TableIdentityKey{
			ResourceID: it.ResourceID,
			Database:   it.Database,
			Schema:     it.Schema,
			Table:      it.Table,
		}] = true
	}
	return out, nil
}

// UpsertFavorite idempotently stars one table for userID, verifying live AccessScope
// on resource_id and enforcing the per-user maximum cap atomically.
func (r *DataDictionaryRepository) UpsertFavorite(
	ctx context.Context,
	userID uint64,
	req model.FavoriteTableUpsertRequest,
	maxPerUser int,
) (model.FavoriteTable, error) {
	if r == nil || r.db == nil {
		return model.FavoriteTable{}, errors.New("data dictionary repository db is nil")
	}
	if maxPerUser <= 0 {
		maxPerUser = model.FavoriteTablesMaxPerUser
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.FavoriteTable{}, fmt.Errorf("begin upsert favorite tx: %w", err)
	}
	defer tx.Rollback()

	meta, err := verifyScopedDatabaseResource(ctx, tx, req.ResourceID)
	if err != nil {
		return model.FavoriteTable{}, err
	}

	// Lock the stable caller user row first to serialize concurrent favorite
	// mutations for this operator. At zero existing favorites, locking only
	// user_favorite_tables acquires compatible InnoDB gap locks that deadlock
	// when two concurrent first-star transactions both try to INSERT.
	var lockedUserID uint64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE id = ? FOR UPDATE`, userID).Scan(&lockedUserID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.FavoriteTable{}, fmt.Errorf("lock user %d for favorite upsert: user not found", userID)
		}
		return model.FavoriteTable{}, fmt.Errorf("lock user %d for favorite upsert: %w", userID, err)
	}

	// Perform a locking current read of caller's favorite rows so count check
	// and idempotent membership detection see committed rows after waiting on
	// the user row lock.
	rows, err := tx.QueryContext(ctx, `
		SELECT resource_id, database_name, schema_name, table_name, created_at
		FROM user_favorite_tables
		WHERE user_id = ?
		FOR UPDATE
	`, userID)
	if err != nil {
		return model.FavoriteTable{}, fmt.Errorf("lock user favorites: %w", err)
	}
	var (
		existingCount int
		alreadyExists bool
		existingAt    time.Time
	)
	for rows.Next() {
		var (
			resID      uint64
			dbN, sc, t string
			createdAt  time.Time
		)
		if scanErr := rows.Scan(&resID, &dbN, &sc, &t, &createdAt); scanErr != nil {
			_ = rows.Close()
			return model.FavoriteTable{}, fmt.Errorf("scan user favorites: %w", scanErr)
		}
		existingCount++
		if resID == req.ResourceID && dbN == req.Database && sc == req.Schema && t == req.Table {
			alreadyExists = true
			existingAt = createdAt.UTC()
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return model.FavoriteTable{}, fmt.Errorf("iterate user favorites: %w", err)
	}
	_ = rows.Close()

	if alreadyExists {
		if err := tx.Commit(); err != nil {
			return model.FavoriteTable{}, fmt.Errorf("commit idempotent favorite tx: %w", err)
		}
		return model.FavoriteTable{
			ResourceID:          req.ResourceID,
			ResourceDisplayName: meta.displayName,
			Engine:              meta.engine,
			Environment:         meta.environment,
			Database:            req.Database,
			Schema:              req.Schema,
			Table:               req.Table,
			CreatedAt:           existingAt,
		}, nil
	}

	if existingCount >= maxPerUser {
		return model.FavoriteTable{}, service.ErrFavoriteTableLimitExceeded
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO user_favorite_tables (user_id, resource_id, database_name, schema_name, table_name, created_at)
		VALUES (?, ?, ?, ?, ?, CURRENT_TIMESTAMP(3))
	`, userID, req.ResourceID, req.Database, req.Schema, req.Table); err != nil {
		return model.FavoriteTable{}, fmt.Errorf("insert user favorite table: %w", err)
	}

	var createdAt time.Time
	if err := tx.QueryRowContext(ctx, `
		SELECT created_at
		FROM user_favorite_tables
		WHERE user_id = ? AND resource_id = ? AND database_name = ? AND schema_name = ? AND table_name = ?
	`, userID, req.ResourceID, req.Database, req.Schema, req.Table).Scan(&createdAt); err != nil {
		return model.FavoriteTable{}, fmt.Errorf("reload favorite created_at: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return model.FavoriteTable{}, fmt.Errorf("commit upsert favorite tx: %w", err)
	}
	return model.FavoriteTable{
		ResourceID:          req.ResourceID,
		ResourceDisplayName: meta.displayName,
		Engine:              meta.engine,
		Environment:         meta.environment,
		Database:            req.Database,
		Schema:              req.Schema,
		Table:               req.Table,
		CreatedAt:           createdAt.UTC(),
	}, nil
}

// DeleteFavorite removes one of userID's own starred tables (idempotent).
// Intentionally caller-isolated without a live AccessScope join on resources so
// operators can always clean up hidden or out-of-scope favorites idempotently.
func (r *DataDictionaryRepository) DeleteFavorite(ctx context.Context, userID uint64, key model.FavoriteTableDeleteKey) error {
	if r == nil || r.db == nil {
		return errors.New("data dictionary repository db is nil")
	}
	if _, err := r.db.ExecContext(ctx, `
		DELETE FROM user_favorite_tables
		WHERE user_id = ?
		  AND resource_id = ?
		  AND database_name = ?
		  AND schema_name = ?
		  AND table_name = ?
	`, userID, key.ResourceID, key.Database, key.Schema, key.Table); err != nil {
		return fmt.Errorf("delete user favorite table: %w", err)
	}
	return nil
}

func decodeTagsJSON(raw []byte) []string {
	if len(raw) == 0 {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return []string{}
	}
	return out
}

var _ service.DataDictionaryRepository = (*DataDictionaryRepository)(nil)
var _ service.DataDictionaryCatalogReader = (*DataDictionaryRepository)(nil)
