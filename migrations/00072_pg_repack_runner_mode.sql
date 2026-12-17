-- +goose Up
-- ControlHub v1.19.0: Widen SQL execution mode CHECK constraints across
-- change_sql_execution_plans, change_sql_executions,
-- sql_rollout_pipeline_stage_targets, and sql_rollout_run_targets to admit
-- controlled PostgreSQL pg_repack online reorganization pull-runner plans.
-- Zero rows are auto-seeded so cross-version Up/Down/Up rollbacks stay clean.

ALTER TABLE change_sql_execution_plans
    DROP CHECK chk_csep_mode,
    ADD CONSTRAINT chk_csep_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl','pg_repack'));

ALTER TABLE change_sql_executions
    DROP CHECK chk_cse_mode,
    ADD CONSTRAINT chk_cse_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl','pg_repack'));

ALTER TABLE sql_rollout_pipeline_stage_targets
    DROP CHECK chk_srpst_exec_mode,
    ADD CONSTRAINT chk_srpst_exec_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl','pg_repack'));

ALTER TABLE sql_rollout_run_targets
    DROP CHECK chk_srrt_exec_mode,
    ADD CONSTRAINT chk_srrt_exec_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl','pg_repack'));

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v119_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v119_down()
BEGIN
    IF EXISTS (SELECT 1 FROM change_sql_executions WHERE execution_mode = 'pg_repack' LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot narrow change_sql_executions.execution_mode while pg_repack executions exist';
    END IF;
    IF EXISTS (SELECT 1 FROM change_sql_execution_plans WHERE execution_mode = 'pg_repack' LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot narrow change_sql_execution_plans.execution_mode while pg_repack plans exist';
    END IF;
    IF EXISTS (SELECT 1 FROM sql_rollout_run_targets WHERE execution_mode = 'pg_repack' LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot narrow sql_rollout_run_targets.execution_mode while pg_repack rollout targets exist';
    END IF;
    IF EXISTS (SELECT 1 FROM sql_rollout_pipeline_stage_targets WHERE execution_mode = 'pg_repack' LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot narrow sql_rollout_pipeline_stage_targets.execution_mode while pg_repack pipeline stage targets exist';
    END IF;
    IF EXISTS (SELECT 1 FROM db_ddl_runners WHERE JSON_CONTAINS(allowed_modes_json, '"pg_repack"') LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot downgrade while db_ddl_runners authorize pg_repack mode';
    END IF;
    IF EXISTS (SELECT 1 FROM db_execution_credentials WHERE JSON_CONTAINS(allowed_modes_json, '"pg_repack"') LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot downgrade while db_execution_credentials authorize pg_repack mode';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v119_down();
DROP PROCEDURE guard_v119_down;

ALTER TABLE sql_rollout_run_targets
    DROP CHECK chk_srrt_exec_mode,
    ADD CONSTRAINT chk_srrt_exec_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl'));

ALTER TABLE sql_rollout_pipeline_stage_targets
    DROP CHECK chk_srpst_exec_mode,
    ADD CONSTRAINT chk_srpst_exec_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl'));

ALTER TABLE change_sql_executions
    DROP CHECK chk_cse_mode,
    ADD CONSTRAINT chk_cse_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl'));

ALTER TABLE change_sql_execution_plans
    DROP CHECK chk_csep_mode,
    ADD CONSTRAINT chk_csep_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl'));
