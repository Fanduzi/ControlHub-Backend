-- +goose Up
-- Phase 4 (v1.24.0 / Issue #438): Cluster-Wide Maintenance Mutex Locks,
-- Controlled AIMD Throttled Data Archiving (throttled_archive), and
-- gh-ost Orphan Shadow Table Safe Cleanup (ghost_orphan_cleanup).
-- Zero rows are auto-seeded so cross-version Up/Down/Up rollbacks stay clean.

CREATE TABLE IF NOT EXISTS db_cluster_maintenance_locks (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate cluster maintenance lock primary key',
    cluster_lock_key VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Deterministic cluster mutual-exclusion key (cluster:<id>, topo:<id>, or instance:<id>)',
    holder_execution_id BIGINT UNSIGNED NOT NULL COMMENT 'Active or unreconciled unknown change_sql_executions.id holding this cluster lock',
    holder_change_request_id BIGINT UNSIGNED NOT NULL COMMENT 'Owning change_requests.id of the lock-holding SQL or maintenance execution',
    holder_target_resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Target database_instance resources.id of the lock-holding execution',
    execution_mode VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Execution mode of the lock-holding run',
    lock_state VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'active' COMMENT 'Lock lifecycle state (active while running/queued/paused/awaiting_cutover, unknown_held while unreconciled unknown)',
    member_resource_ids_json JSON NOT NULL COMMENT 'Sorted JSON array of component database_instance resources.id covered by this cluster lock',
    acquired_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when this cluster maintenance lock was acquired',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when this cluster maintenance lock was last updated',
    UNIQUE KEY uk_dcml_cluster_lock_key (cluster_lock_key),
    UNIQUE KEY uk_dcml_holder_execution (holder_execution_id),
    KEY ix_dcml_state_acquired (lock_state, acquired_at, id),
    KEY ix_dcml_holder_target (holder_target_resource_id),
    CONSTRAINT chk_dcml_cluster_lock_key CHECK (cluster_lock_key <> ''),
    CONSTRAINT chk_dcml_lock_state CHECK (lock_state IN ('active','unknown_held')),
    CONSTRAINT chk_dcml_execution_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl','pg_repack','throttled_archive','ghost_orphan_cleanup')),
    CONSTRAINT fk_dcml_holder_execution FOREIGN KEY (holder_execution_id) REFERENCES change_sql_executions(id) ON DELETE RESTRICT,
    CONSTRAINT fk_dcml_holder_change FOREIGN KEY (holder_change_request_id) REFERENCES change_requests(id) ON DELETE RESTRICT,
    CONSTRAINT fk_dcml_holder_target FOREIGN KEY (holder_target_resource_id) REFERENCES resources(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Cluster-wide maintenance mutual exclusion locks held across active and unreconciled unknown SQL and maintenance executions';

ALTER TABLE change_sql_execution_plans
    DROP CHECK chk_csep_mode,
    ADD CONSTRAINT chk_csep_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl','pg_repack','throttled_archive','ghost_orphan_cleanup'));

ALTER TABLE change_sql_executions
    DROP CHECK chk_cse_mode,
    ADD CONSTRAINT chk_cse_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl','pg_repack','throttled_archive','ghost_orphan_cleanup'));

ALTER TABLE sql_rollout_pipeline_stage_targets
    DROP CHECK chk_srpst_exec_mode,
    ADD CONSTRAINT chk_srpst_exec_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl','pg_repack','throttled_archive','ghost_orphan_cleanup'));

ALTER TABLE sql_rollout_run_targets
    DROP CHECK chk_srrt_exec_mode,
    ADD CONSTRAINT chk_srrt_exec_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl','pg_repack','throttled_archive','ghost_orphan_cleanup'));

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v124_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v124_down()
BEGIN
    IF EXISTS (SELECT 1 FROM db_cluster_maintenance_locks LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop db_cluster_maintenance_locks while active or unknown_held lock rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM change_sql_executions WHERE execution_mode IN ('throttled_archive','ghost_orphan_cleanup') LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot narrow change_sql_executions.execution_mode while throttled_archive or ghost_orphan_cleanup executions exist';
    END IF;
    IF EXISTS (SELECT 1 FROM change_sql_execution_plans WHERE execution_mode IN ('throttled_archive','ghost_orphan_cleanup') LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot narrow change_sql_execution_plans.execution_mode while throttled_archive or ghost_orphan_cleanup plans exist';
    END IF;
    IF EXISTS (SELECT 1 FROM sql_rollout_run_targets WHERE execution_mode IN ('throttled_archive','ghost_orphan_cleanup') LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot narrow sql_rollout_run_targets.execution_mode while throttled_archive or ghost_orphan_cleanup rollout targets exist';
    END IF;
    IF EXISTS (SELECT 1 FROM sql_rollout_pipeline_stage_targets WHERE execution_mode IN ('throttled_archive','ghost_orphan_cleanup') LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot narrow sql_rollout_pipeline_stage_targets.execution_mode while throttled_archive or ghost_orphan_cleanup pipeline stage targets exist';
    END IF;
    IF EXISTS (
        SELECT 1 FROM db_ddl_runners
        WHERE JSON_CONTAINS(allowed_modes_json, '"throttled_archive"')
           OR JSON_CONTAINS(allowed_modes_json, '"ghost_orphan_cleanup"')
        LIMIT 1
    ) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot downgrade while db_ddl_runners authorize throttled_archive or ghost_orphan_cleanup mode';
    END IF;
    IF EXISTS (
        SELECT 1 FROM db_execution_credentials
        WHERE JSON_CONTAINS(allowed_modes_json, '"throttled_archive"')
           OR JSON_CONTAINS(allowed_modes_json, '"ghost_orphan_cleanup"')
        LIMIT 1
    ) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot downgrade while db_execution_credentials authorize throttled_archive or ghost_orphan_cleanup mode';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v124_down();
DROP PROCEDURE guard_v124_down;

ALTER TABLE sql_rollout_run_targets
    DROP CHECK chk_srrt_exec_mode,
    ADD CONSTRAINT chk_srrt_exec_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl','pg_repack'));

ALTER TABLE sql_rollout_pipeline_stage_targets
    DROP CHECK chk_srpst_exec_mode,
    ADD CONSTRAINT chk_srpst_exec_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl','pg_repack'));

ALTER TABLE change_sql_executions
    DROP CHECK chk_cse_mode,
    ADD CONSTRAINT chk_cse_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl','pg_repack'));

ALTER TABLE change_sql_execution_plans
    DROP CHECK chk_csep_mode,
    ADD CONSTRAINT chk_csep_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl','pg_repack'));

DROP TABLE IF EXISTS db_cluster_maintenance_locks;
