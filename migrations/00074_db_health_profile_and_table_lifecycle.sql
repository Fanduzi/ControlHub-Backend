-- +goose Up
-- Phase 2 (v1.22.0 / Issue #436): Cross-Engine Database Health Profile, Configurable Scoring Governance & Single-Table Full Lifecycle Timeline.
-- Zero rows are auto-seeded so cross-version Up/Down/Up rollbacks stay clean.

CREATE TABLE IF NOT EXISTS db_health_scoring_policies (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate health scoring policy primary key',
    scope_key VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Policy scope key (default, tier:production, tier:staging, tier:development, tier:test, engine:mysql, engine:tidb, engine:postgresql)',
    weights_json JSON NOT NULL COMMENT 'JSON weights object (schemaDesign, indexHygiene, storageBloat, capacityRunway, runtimeStability; non-negative integers summing to 100)',
    thresholds_json JSON NOT NULL COMMENT 'JSON thresholds object (largeTableGib, bloatPctWarn, bloatPctCrit, autoIncPctWarn, autoIncPctCrit, unusedIndexMinMib, capacityTargetGib, runwayDaysWarn, runwayDaysCrit)',
    updated_by_user_id BIGINT UNSIGNED NULL COMMENT 'Global administrator users.id who last updated this scoring policy; NULL when unset',
    version BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic optimistic-concurrency policy version starting at 1',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC row creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC row update timestamp',
    UNIQUE KEY uk_db_hsp_scope_key (scope_key),
    KEY idx_db_hsp_updated_by (updated_by_user_id),
    CONSTRAINT chk_db_hsp_scope_key CHECK (scope_key IN ('default','tier:production','tier:staging','tier:development','tier:test','engine:mysql','engine:tidb','engine:postgresql')),
    CONSTRAINT chk_db_hsp_version CHECK (version >= 1),
    CONSTRAINT fk_db_hsp_updated_by FOREIGN KEY (updated_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Admin-governed per-scope database health profile scoring weights and thresholds';

CREATE TABLE IF NOT EXISTS db_health_profile_snapshots (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate database health profile snapshot primary key',
    resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Target database_instance CI resources.id',
    target_generation BIGINT UNSIGNED NOT NULL COMMENT 'Pinned db_diagnostic_targets.target_generation isolating history across target rebinds',
    engine VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Target database engine family (mysql, tidb, postgresql)',
    captured_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when this health profile snapshot was captured',
    capability_status VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Honest health profile collection status (available, partial, unavailable, permission_denied, unconfigured, drift, unsupported)',
    overall_score TINYINT UNSIGNED NULL COMMENT 'Deterministic weighted 0..100 health score; NULL when zero checks succeeded',
    grade VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Deterministic letter grade derived from overall_score (A, B, C, D, F, unknown)',
    policy_scope_key VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'default' COMMENT 'Resolved scoring policy scope key applied to this snapshot',
    policy_version BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Resolved scoring policy version applied to this snapshot',
    total_storage_bytes BIGINT UNSIGNED NULL COMMENT 'Measured total user-table storage in bytes (data plus index) at capture time; NULL when unmeasurable',
    estimated_daily_growth_bytes BIGINT NULL COMMENT 'Signed linear-regression storage growth rate in bytes per day; NULL when fewer than 2 samples or elapsed span under 1 hour',
    days_until_capacity_threshold INT UNSIGNED NULL COMMENT 'Estimated days remaining until configured capacityTargetGib threshold; NULL when growth is non-positive or unknown',
    profile_json JSON NOT NULL COMMENT 'Sanitized zero-PII health profile payload JSON (dimensions, check matrix, findings with actionHints, capacity forecast, workload profile)',
    KEY idx_db_hp_res_gen_time (resource_id, target_generation, captured_at, id),
    KEY idx_db_hp_captured (captured_at, id),
    CONSTRAINT chk_db_hp_gen CHECK (target_generation >= 1),
    CONSTRAINT chk_db_hp_engine CHECK (engine IN ('mysql','tidb','postgresql')),
    CONSTRAINT chk_db_hp_cap CHECK (capability_status IN ('available','partial','unavailable','permission_denied','unconfigured','drift','unsupported')),
    CONSTRAINT chk_db_hp_score CHECK (overall_score IS NULL OR overall_score <= 100),
    CONSTRAINT chk_db_hp_grade CHECK (grade IN ('A','B','C','D','F','unknown')),
    CONSTRAINT chk_db_hp_policy_scope CHECK (policy_scope_key IN ('default','tier:production','tier:staging','tier:development','tier:test','engine:mysql','engine:tidb','engine:postgresql')),
    CONSTRAINT chk_db_hp_policy_ver CHECK (policy_version >= 1),
    CONSTRAINT fk_db_hp_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Time-series zero-PII cross-engine database health profile snapshots, scores, and capacity forecasts';

CREATE TABLE IF NOT EXISTS db_table_size_snapshots (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate table size snapshot primary key',
    resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Target database_instance CI resources.id',
    target_generation BIGINT UNSIGNED NOT NULL COMMENT 'Pinned db_diagnostic_targets.target_generation isolating size curves across target rebinds',
    engine VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Target database engine family (mysql, tidb, postgresql)',
    captured_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when this table storage sample was captured',
    database_name VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL DEFAULT '' COMMENT 'Physical database or schema name (exact binary collation preserving case)',
    table_name VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL COMMENT 'Physical table name (exact binary collation preserving case)',
    data_bytes BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Table data storage size in bytes at capture time',
    index_bytes BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Table index storage size in bytes at capture time',
    free_or_dead_bytes BIGINT UNSIGNED NULL COMMENT 'Reclaimable free space (MySQL DATA_FREE) or estimated dead-tuple bloat bytes; NULL when engine does not report it',
    estimated_rows BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Estimated live row count from catalog statistics at capture time',
    bloat_ratio_pct DECIMAL(6,2) NULL COMMENT 'Measured fragmentation or dead-tuple ratio percentage (0.00..100.00); NULL when unmeasurable',
    KEY idx_db_ts_res_gen_tbl_time (resource_id, target_generation, database_name, table_name, captured_at, id),
    KEY idx_db_ts_res_gen_time (resource_id, target_generation, captured_at, id),
    KEY idx_db_ts_captured (captured_at, id),
    CONSTRAINT chk_db_ts_gen CHECK (target_generation >= 1),
    CONSTRAINT chk_db_ts_engine CHECK (engine IN ('mysql','tidb','postgresql')),
    CONSTRAINT chk_db_ts_table CHECK (table_name <> ''),
    CONSTRAINT chk_db_ts_bloat CHECK (bloat_ratio_pct IS NULL OR (bloat_ratio_pct >= 0.00 AND bloat_ratio_pct <= 100.00)),
    CONSTRAINT fk_db_ts_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Time-series per-table storage, row count, and fragmentation snapshots for capacity forecasting and lifecycle timelines';

CREATE TABLE IF NOT EXISTS db_table_schema_snapshots (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate table canonical schema snapshot primary key',
    resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Target database_instance CI resources.id',
    target_generation BIGINT UNSIGNED NOT NULL COMMENT 'Pinned db_diagnostic_targets.target_generation isolating DDL versions across target rebinds',
    engine VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Target database engine family (mysql, tidb, postgresql)',
    database_name VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL DEFAULT '' COMMENT 'Physical database or schema name (exact binary collation preserving case)',
    table_name VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL COMMENT 'Physical table name (exact binary collation preserving case)',
    version_number INT UNSIGNED NOT NULL COMMENT 'Monotonic DDL version number starting at 1 per (resource_id, target_generation, database_name, table_name)',
    canonical_ddl_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Lowercase hex SHA-256 digest of noise-stripped canonical_ddl used for idempotent deduplication',
    canonical_ddl MEDIUMTEXT NOT NULL COMMENT 'Normalized CREATE TABLE DDL with volatile options such as AUTO_INCREMENT stripped (capped at 256 KiB)',
    captured_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when this canonical DDL version was first observed',
    UNIQUE KEY uk_db_tsc_res_gen_tbl_ver (resource_id, target_generation, database_name, table_name, version_number),
    KEY idx_db_tsc_res_gen_tbl_time (resource_id, target_generation, database_name, table_name, captured_at, id),
    KEY idx_db_tsc_captured (captured_at, id),
    CONSTRAINT chk_db_tsc_gen CHECK (target_generation >= 1),
    CONSTRAINT chk_db_tsc_engine CHECK (engine IN ('mysql','tidb','postgresql')),
    CONSTRAINT chk_db_tsc_table CHECK (table_name <> ''),
    CONSTRAINT chk_db_tsc_ver CHECK (version_number >= 1),
    CONSTRAINT chk_db_tsc_sha CHECK (CHAR_LENGTH(canonical_ddl_sha256) = 64),
    CONSTRAINT fk_db_tsc_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Noise-filtered deduplicated per-table canonical CREATE TABLE DDL version history for single-table lifecycle timelines';

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v122_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v122_down()
BEGIN
    IF EXISTS (SELECT 1 FROM db_table_schema_snapshots LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop db_table_schema_snapshots while table schema snapshot rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM db_table_size_snapshots LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop db_table_size_snapshots while table size snapshot rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM db_health_profile_snapshots LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop db_health_profile_snapshots while health profile snapshot rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM db_health_scoring_policies LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop db_health_scoring_policies while scoring policy rows exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v122_down();
DROP PROCEDURE guard_v122_down;

DROP TABLE IF EXISTS db_table_schema_snapshots;
DROP TABLE IF EXISTS db_table_size_snapshots;
DROP TABLE IF EXISTS db_health_profile_snapshots;
DROP TABLE IF EXISTS db_health_scoring_policies;
