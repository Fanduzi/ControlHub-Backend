-- +goose Up
-- Phase 5 (v1.11.0 Wave 2): Top SQL Slow Query Digest Snapshots & Incremental Trend Storage.
-- Zero rows are auto-seeded so cross-version Up/Down/Up rollbacks stay clean.

CREATE TABLE IF NOT EXISTS db_slow_query_snapshots (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate slow query digest snapshot primary key',
    resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Target database_instance CI resources.id',
    target_generation BIGINT UNSIGNED NOT NULL COMMENT 'Target binding generation when this snapshot was captured (isolates history across rebinds)',
    engine VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Target database engine family (mysql, tidb, postgresql)',
    captured_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when this slow query snapshot was captured',
    schema_name VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL DEFAULT '' COMMENT 'Normalized database or schema name associated with this statement digest (exact binary collation matching Go collector keys)',
    digest VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Engine-native normalized statement digest or PostgreSQL queryid',
    digest_text VARCHAR(512) NULL COMMENT 'Sanitized engine-native normalized digest template (NULL when withheld or PostgreSQL queryid-only; zero raw SQL literals)',
    count_star BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Cumulative statement execution count at capture time',
    total_latency_ms DECIMAL(18,2) NOT NULL DEFAULT 0.00 COMMENT 'Cumulative total execution latency in milliseconds at capture time',
    avg_latency_ms DECIMAL(14,2) NOT NULL DEFAULT 0.00 COMMENT 'Observed average execution latency in milliseconds at capture time',
    max_latency_ms DECIMAL(14,2) NOT NULL DEFAULT 0.00 COMMENT 'Observed maximum execution latency in milliseconds at capture time',
    rows_examined BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Cumulative rows examined at capture time',
    rows_sent BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Cumulative rows returned or affected at capture time',
    created_tmp_disk_tables BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Cumulative on-disk temporary tables created at capture time',
    full_scan_count BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Cumulative full table scan count (no_index_used + no_good_index_used) at capture time',
    shared_blks_read BIGINT UNSIGNED NULL COMMENT 'PostgreSQL cumulative shared_blks_read at capture time; NULL for non-PG engines',
    shared_blks_hit BIGINT UNSIGNED NULL COMMENT 'PostgreSQL cumulative shared_blks_hit at capture time; NULL for non-PG engines',
    cop_task_count BIGINT UNSIGNED NULL COMMENT 'TiDB cumulative coprocessor task count at capture time; NULL for non-TiDB engines',
    delta_count_star BIGINT UNSIGNED NULL COMMENT 'Non-negative execution count delta since previous snapshot for the same digest; NULL on baseline or counter reset',
    delta_total_latency_ms DECIMAL(18,2) NULL COMMENT 'Non-negative total latency delta in milliseconds since previous snapshot; NULL on baseline or counter reset',
    delta_rows_examined BIGINT UNSIGNED NULL COMMENT 'Non-negative rows examined delta since previous snapshot; NULL on baseline or counter reset',
    delta_full_scan_count BIGINT UNSIGNED NULL COMMENT 'Non-negative full table scan delta since previous snapshot; NULL on baseline or counter reset',
    counter_reset_detected TINYINT(1) NOT NULL DEFAULT 0 COMMENT '1 when cumulative counters decreased relative to the previous snapshot indicating stats reset or server restart',
    KEY idx_db_sq_snap_res_gen_time (resource_id, target_generation, captured_at, id),
    KEY idx_db_sq_snap_res_gen_digest (resource_id, target_generation, digest, schema_name, captured_at, id),
    KEY idx_db_sq_snap_captured (captured_at, id),
    CONSTRAINT chk_db_sq_snap_engine CHECK (engine IN ('mysql','tidb','postgresql')),
    CONSTRAINT chk_db_sq_snap_gen CHECK (target_generation >= 1),
    CONSTRAINT chk_db_sq_snap_digest CHECK (digest <> ''),
    CONSTRAINT chk_db_sq_snap_reset CHECK (counter_reset_detected IN (0, 1)),
    CONSTRAINT fk_db_sq_snap_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Time-series zero-PII slow query digest snapshots and non-negative incremental deltas scoped by resource_id and target_generation';

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v111_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v111_down()
BEGIN
    IF EXISTS (SELECT 1 FROM db_slow_query_snapshots LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop db_slow_query_snapshots while slow query snapshot rows exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v111_down();
DROP PROCEDURE guard_v111_down;

DROP TABLE IF EXISTS db_slow_query_snapshots;
