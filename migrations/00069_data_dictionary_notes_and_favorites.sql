-- +goose Up
-- ControlHub v1.15.0: Global Data Dictionary team business notes and personal favorite tables.
-- Zero rows are auto-seeded so cross-version Up/Down/Up rollbacks stay clean.

CREATE TABLE schema_catalog_notes (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT 'Surrogate business note primary key',
    resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Target database_instance CI resources.id',
    database_name VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL COMMENT 'Target database name (exact binary collation preserving case-sensitive identities)',
    schema_name VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL DEFAULT '' COMMENT 'Target schema name (empty for MySQL/TiDB, e.g. public for PostgreSQL)',
    table_name VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL COMMENT 'Target table or view name (exact binary collation)',
    column_name VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL DEFAULT '' COMMENT 'Target column name (empty for table-level note, exact binary collation)',
    business_note VARCHAR(1024) NOT NULL COMMENT 'Team business description and enum/domain notes (1..1000 runes)',
    tags_json JSON NOT NULL COMMENT 'JSON array of bounded team business tags (0..8 items)',
    updated_by_user_id BIGINT UNSIGNED NULL COMMENT 'Operator users.id who last updated this note',
    created_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3) COMMENT 'UTC last update timestamp',
    PRIMARY KEY (id),
    UNIQUE KEY uk_schema_catalog_notes_target (resource_id, database_name, schema_name, table_name, column_name),
    KEY idx_schema_catalog_notes_updated (updated_at),
    CONSTRAINT fk_schema_catalog_notes_resource FOREIGN KEY (resource_id) REFERENCES resources (id) ON DELETE CASCADE,
    CONSTRAINT fk_schema_catalog_notes_user FOREIGN KEY (updated_by_user_id) REFERENCES users (id) ON DELETE SET NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Team-shared business notes and tags for database tables and columns';

CREATE TABLE user_favorite_tables (
    user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id',
    resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Target database_instance CI resources.id',
    database_name VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL COMMENT 'Target database name (exact binary collation preserving case-sensitive identities)',
    schema_name VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL DEFAULT '' COMMENT 'Target schema name (empty for MySQL/TiDB)',
    table_name VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL COMMENT 'Target table or view name (exact binary collation)',
    created_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) COMMENT 'UTC timestamp when table was starred',
    PRIMARY KEY (user_id, resource_id, database_name, schema_name, table_name),
    KEY idx_user_favorite_tables_user_created (user_id, created_at),
    KEY idx_user_favorite_tables_resource (resource_id),
    CONSTRAINT fk_user_favorite_tables_user FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE,
    CONSTRAINT fk_user_favorite_tables_resource FOREIGN KEY (resource_id) REFERENCES resources (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Personal operator-starred database tables for quick dictionary and workbench access';

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v115_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v115_down()
BEGIN
    IF EXISTS (SELECT 1 FROM schema_catalog_notes LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop schema_catalog_notes while business note rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM user_favorite_tables LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop user_favorite_tables while favorite table rows exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v115_down();
DROP PROCEDURE guard_v115_down;

DROP TABLE IF EXISTS user_favorite_tables;
DROP TABLE IF EXISTS schema_catalog_notes;
