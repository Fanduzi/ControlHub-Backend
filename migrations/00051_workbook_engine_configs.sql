-- +goose Up
CREATE TABLE IF NOT EXISTS workbook_engine_configs (
    resource_id BIGINT UNSIGNED NOT NULL PRIMARY KEY COMMENT 'Database instance resources.id owning this governed workbook engine configuration',
    engine VARCHAR(32) NOT NULL COMMENT 'Workbook engine identifier (clickhouse, redis, or mongodb)',
    credential_ref VARCHAR(128) NOT NULL COMMENT 'Opaque uppercase credential reference resolved via Managed Vault or env fallback',
    environment_policy VARCHAR(32) NOT NULL DEFAULT 'non_prod_only' COMMENT 'Environment execution policy (disabled, non_prod_only, or all_environments)',
    enabled TINYINT(1) NOT NULL DEFAULT 1 COMMENT 'Whether this DB-managed workbook target configuration is active (1=enabled, 0=disabled)',
    version BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic configuration version incremented atomically on every upsert for generation and snapshot invalidation',
    config_json MEDIUMTEXT NOT NULL COMMENT 'Validated engine-specific workbook configuration JSON without passwords or DSNs',
    updated_by_user_id BIGINT UNSIGNED NULL COMMENT 'Operator users.id that last created or updated this configuration; NULL if unset',
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP COMMENT 'UTC creation timestamp',
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP COMMENT 'UTC last modification timestamp',
    KEY idx_workbook_engine_configs_engine_enabled (engine, enabled),
    CONSTRAINT fk_workbook_engine_configs_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE CASCADE,
    CONSTRAINT chk_workbook_engine_configs_engine CHECK (engine IN ('clickhouse', 'redis', 'mongodb')),
    CONSTRAINT chk_workbook_engine_configs_env_policy CHECK (environment_policy IN ('disabled', 'non_prod_only', 'all_environments'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='DB-managed governed workbook engine target configurations for ClickHouse, Redis, and MongoDB';

-- +goose Down
DROP TABLE IF EXISTS workbook_engine_configs;
