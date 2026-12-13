-- +goose Up
-- Phase 5 (v1.9.0 Wave 1): Controlled SQL Change Execution Engine Foundation (#397).
-- Zero rows are auto-seeded so cross-version Up/Down/Up rollbacks stay clean.

CREATE TABLE IF NOT EXISTS db_execution_credentials (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate database execution credential primary key',
    name VARCHAR(128) NOT NULL COMMENT 'Workspace-unique database execution credential display name',
    resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Bound active database_instance CI resources.id',
    engine VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Target database engine family (mysql, tidb, postgresql)',
    bound_host VARCHAR(255) NOT NULL COMMENT 'Pinned database_instance typed-profile host verified against live CMDB on every compile and execution',
    bound_port INT UNSIGNED NOT NULL COMMENT 'Pinned database_instance typed-profile port (1..65535) verified against live CMDB on every compile and execution',
    allowed_databases_json JSON NOT NULL COMMENT 'Non-empty explicit JSON allowlist of target database names (system schemas forbidden)',
    allowed_modes_json JSON NOT NULL COMMENT 'Non-empty JSON allowlist of permitted execution modes for this credential',
    max_dml_rows_per_change INT UNSIGNED NOT NULL DEFAULT 50000 COMMENT 'Upper row-mutation ceiling enforced per single-change execution (1..500000)',
    secret_ref CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Random 32-hex immutable Vault AAD binding reference',
    dsn_ciphertext TEXT NOT NULL COMMENT 'Vault-sealed write-capable DSN ciphertext bound to AAD db-exec-cred:<secret_ref>',
    key_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Vault key identifier that sealed dsn_ciphertext',
    enabled TINYINT(1) NOT NULL DEFAULT 1 COMMENT '1 when this execution credential may compile plans and execute approved changes',
    version BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic optimistic concurrency version incremented on administrative mutations',
    policy_version BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic security policy version incremented on host/port/databases/modes/DSN/cap edits (preserved across pure Vault key rewrap)',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Global administrator users.id who created this execution credential',
    updated_by_user_id BIGINT UNSIGNED NULL COMMENT 'Global administrator users.id who last updated this execution credential',
    rotated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when the encrypted DSN secret was last set or rotated',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_db_exec_creds_name (name),
    UNIQUE KEY uk_db_exec_creds_secret_ref (secret_ref),
    KEY idx_db_exec_creds_resource_enabled (resource_id, enabled, id),
    KEY idx_db_exec_creds_created_by (created_by_user_id),
    KEY idx_db_exec_creds_updated_by (updated_by_user_id),
    CONSTRAINT chk_db_exec_creds_name CHECK (name <> ''),
    CONSTRAINT chk_db_exec_creds_engine CHECK (engine IN ('mysql','tidb','postgresql')),
    CONSTRAINT chk_db_exec_creds_host CHECK (bound_host <> ''),
    CONSTRAINT chk_db_exec_creds_port CHECK (bound_port >= 1 AND bound_port <= 65535),
    CONSTRAINT chk_db_exec_creds_max_dml CHECK (max_dml_rows_per_change >= 1 AND max_dml_rows_per_change <= 500000),
    CONSTRAINT chk_db_exec_creds_secret_ref CHECK (CHAR_LENGTH(secret_ref) = 32),
    CONSTRAINT chk_db_exec_creds_key_id CHECK (key_id <> ''),
    CONSTRAINT chk_db_exec_creds_version CHECK (version >= 1),
    CONSTRAINT chk_db_exec_creds_policy_ver CHECK (policy_version >= 1),
    CONSTRAINT fk_db_exec_creds_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE RESTRICT,
    CONSTRAINT fk_db_exec_creds_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_db_exec_creds_updated_by FOREIGN KEY (updated_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Vault-sealed write-capable SQL change execution credentials isolated from query workbench and diagnostics credentials';

CREATE TABLE IF NOT EXISTS change_sql_execution_plans (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate immutable SQL execution plan primary key',
    change_request_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent change_requests.id owning this immutable execution plan',
    precheck_id BIGINT UNSIGNED NOT NULL COMMENT 'Immutable change_sql_prechecks.id compiled into this execution plan',
    change_spec_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Lowercase 64-hex SHA-256 snapshot of change_requests.spec_sha256 at compile time',
    original_sql_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Lowercase 64-hex SHA-256 digest of the source SQL precheck text',
    plan_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Canonical deterministic SHA-256 digest over plan metadata, rendered steps, and execution bounds',
    physical_engine VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Verified physical target database engine (mysql, tidb, postgresql)',
    server_flavor VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '' COMMENT 'Observed server flavor at plan compile time',
    engine_version VARCHAR(128) NOT NULL DEFAULT '' COMMENT 'Bounded sanitized target server version observed at plan compile time',
    target_resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Target database_instance CI resources.id bound to this plan',
    target_environment_tier VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Immutable target environment tier snapshot at plan compile time',
    database_name VARCHAR(128) NOT NULL COMMENT 'Approved target database name verified against credential allowlist',
    schema_name VARCHAR(128) NOT NULL DEFAULT '' COMMENT 'Optional target schema name (e.g. PostgreSQL schema)',
    exec_credential_id BIGINT UNSIGNED NOT NULL COMMENT 'Pinned db_execution_credentials.id authorized for this plan',
    exec_credential_policy_version BIGINT UNSIGNED NOT NULL COMMENT 'Pinned db_execution_credentials.policy_version verified at admission and worker dispatch',
    execution_mode VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Closed compiled execution mode (e.g. dml_single_tx)',
    rendered_steps_json JSON NOT NULL COMMENT 'Immutable compiled executable steps and rendered SQL reviewed before approval',
    bounds_json JSON NOT NULL COMMENT 'Immutable execution safety bounds JSON (maxAffectedRows, statementTimeoutSec, batchSize, maxLagMs, cutoverRequired)',
    external_audit_json JSON NULL COMMENT 'Optional sanitized external DeltaScope Server audit verdict and findings summary JSON',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id who compiled this immutable plan (distinct from approver)',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when this immutable plan was compiled',
    KEY idx_csep_change_id (change_request_id, id),
    KEY idx_csep_change_plan_sha (change_request_id, plan_sha256),
    KEY idx_csep_precheck (precheck_id),
    KEY idx_csep_target (target_resource_id),
    KEY idx_csep_cred (exec_credential_id),
    KEY idx_csep_created_by (created_by_user_id),
    CONSTRAINT chk_csep_spec_sha CHECK (CHAR_LENGTH(change_spec_sha256) = 64),
    CONSTRAINT chk_csep_sql_sha CHECK (CHAR_LENGTH(original_sql_sha256) = 64),
    CONSTRAINT chk_csep_plan_sha CHECK (CHAR_LENGTH(plan_sha256) = 64),
    CONSTRAINT chk_csep_engine CHECK (physical_engine IN ('mysql','tidb','postgresql')),
    CONSTRAINT chk_csep_env_tier CHECK (target_environment_tier <> ''),
    CONSTRAINT chk_csep_db_name CHECK (database_name <> ''),
    CONSTRAINT chk_csep_cred_policy_ver CHECK (exec_credential_policy_version >= 1),
    CONSTRAINT chk_csep_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl')),
    CONSTRAINT fk_csep_change_request FOREIGN KEY (change_request_id) REFERENCES change_requests(id) ON DELETE RESTRICT,
    CONSTRAINT fk_csep_precheck FOREIGN KEY (precheck_id) REFERENCES change_sql_prechecks(id) ON DELETE RESTRICT,
    CONSTRAINT fk_csep_target_resource FOREIGN KEY (target_resource_id) REFERENCES resources(id) ON DELETE RESTRICT,
    CONSTRAINT fk_csep_exec_cred FOREIGN KEY (exec_credential_id) REFERENCES db_execution_credentials(id) ON DELETE RESTRICT,
    CONSTRAINT fk_csep_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Immutable compiled SQL execution plans pinned to governed change requests at approval time';

ALTER TABLE change_requests
    MODIFY COLUMN change_type VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Closed operational change category',
    ADD COLUMN execution_kind VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'manual'
        COMMENT 'Execution governance path for this change request (manual or managed_sql)'
        AFTER change_type,
    ADD COLUMN approved_sql_execution_plan_id BIGINT UNSIGNED NULL
        COMMENT 'Pinned immutable change_sql_execution_plans.id bound at approval time for managed_sql changes'
        AFTER approved_sql_precheck_id,
    ADD KEY idx_cr_approved_sql_exec_plan (approved_sql_execution_plan_id),
    ADD CONSTRAINT chk_cr_change_type CHECK (change_type IN ('deployment','config','database_ddl','database_dml','infrastructure','runbook','other')),
    ADD CONSTRAINT chk_cr_execution_kind CHECK (execution_kind IN ('manual','managed_sql')),
    ADD CONSTRAINT fk_cr_approved_sql_exec_plan
        FOREIGN KEY (approved_sql_execution_plan_id) REFERENCES change_sql_execution_plans(id) ON DELETE RESTRICT;

CREATE TABLE IF NOT EXISTS db_ddl_runners (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate external pull-based DDL runner primary key',
    name VARCHAR(128) NOT NULL COMMENT 'Workspace-unique DDL runner display name',
    runner_key VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Stable machine-readable DDL runner lookup key',
    token_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'SHA-256 hash of active runner bearer token (chdr_*)',
    previous_token_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Optional SHA-256 hash of previous runner token during bounded rotation grace window',
    previous_token_expires_at DATETIME(6) NULL COMMENT 'UTC expiration timestamp for previous_token_hash grace window',
    scope_environment_id BIGINT UNSIGNED NULL COMMENT 'Optional environments.id scope boundary for this runner',
    allowed_resource_ids_json JSON NOT NULL COMMENT 'JSON allowlist of database_instance resources.id this runner may service',
    allowed_modes_json JSON NOT NULL COMMENT 'JSON allowlist of execution modes this runner may execute',
    pinned_image_digest VARCHAR(128) NOT NULL DEFAULT '' COMMENT 'Optional pinned container image digest attested by the runner',
    tool_versions_json JSON NULL COMMENT 'Optional sanitized external tool version metadata reported on runner heartbeat',
    last_heartbeat_at DATETIME(6) NULL COMMENT 'UTC timestamp of the most recent authenticated runner heartbeat',
    status VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'active' COMMENT 'Runner lifecycle status (active, draining, revoked)',
    version BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic optimistic concurrency version incremented on runner mutations',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Global administrator users.id who registered this runner',
    updated_by_user_id BIGINT UNSIGNED NULL COMMENT 'Global administrator users.id who last updated this runner',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_db_ddl_runners_name (name),
    UNIQUE KEY uk_db_ddl_runners_key (runner_key),
    UNIQUE KEY uk_db_ddl_runners_token_hash (token_hash),
    KEY idx_db_ddl_runners_env_status (scope_environment_id, status, id),
    KEY idx_db_ddl_runners_created_by (created_by_user_id),
    KEY idx_db_ddl_runners_updated_by (updated_by_user_id),
    CONSTRAINT chk_db_ddl_runners_name CHECK (name <> ''),
    CONSTRAINT chk_db_ddl_runners_key CHECK (runner_key <> ''),
    CONSTRAINT chk_db_ddl_runners_token_hash CHECK (CHAR_LENGTH(token_hash) = 64),
    CONSTRAINT chk_db_ddl_runners_prev_hash CHECK (previous_token_hash IS NULL OR CHAR_LENGTH(previous_token_hash) = 64),
    CONSTRAINT chk_db_ddl_runners_status CHECK (status IN ('active','draining','revoked')),
    CONSTRAINT chk_db_ddl_runners_version CHECK (version >= 1),
    CONSTRAINT fk_db_ddl_runners_env FOREIGN KEY (scope_environment_id) REFERENCES environments(id) ON DELETE RESTRICT,
    CONSTRAINT fk_db_ddl_runners_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_db_ddl_runners_updated_by FOREIGN KEY (updated_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Pull-based external DDL runner registrations with rotating token hashes and resource/mode allowlists';

CREATE TABLE IF NOT EXISTS change_sql_executions (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate managed SQL execution primary key',
    execution_key VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Stable human-readable execution key (e.g. SQLEXEC-000001)',
    change_request_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent change_requests.id owning this 1:1 managed execution',
    plan_id BIGINT UNSIGNED NOT NULL COMMENT 'Pinned immutable change_sql_execution_plans.id being executed',
    precheck_id BIGINT UNSIGNED NOT NULL COMMENT 'Pinned immutable change_sql_prechecks.id verified at admission',
    target_resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Target database_instance CI resources.id',
    canonical_db_key VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL COMMENT 'Non-empty normalized database-wide mutual-exclusion reservation key across all engines',
    status VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'queued' COMMENT 'Managed SQL execution lifecycle status',
    active_lock_key VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin GENERATED ALWAYS AS (CASE WHEN status IN ('succeeded','failed','cancelled','rolled_back') THEN NULL ELSE canonical_db_key END) STORED COMMENT 'Derived lock key holding DB-level mutual exclusion across active and unknown states while releasing on proven terminal states',
    exec_credential_id BIGINT UNSIGNED NOT NULL COMMENT 'Pinned db_execution_credentials.id used for execution',
    exec_credential_policy_version BIGINT UNSIGNED NOT NULL COMMENT 'Pinned db_execution_credentials.policy_version verified at admission and dispatch',
    engine VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Target database engine family (mysql, tidb, postgresql)',
    execution_mode VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Pinned execution mode from change_sql_execution_plans',
    initiated_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id who admitted this execution',
    step_up_proof_ref VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '' COMMENT 'Opaque non-secret reference to verified Step-Up TOTP proof on production admission',
    worker_id VARCHAR(128) NULL COMMENT 'Replica worker identifier currently holding execution lease',
    runner_id BIGINT UNSIGNED NULL COMMENT 'Optional db_ddl_runners.id assigned for external DDL execution',
    lease_token CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Random 32-hex fencing lease token for the active worker attempt',
    lease_expires_at DATETIME(6) NULL COMMENT 'UTC lease expiration timestamp for crash/unknown sweep detection',
    attempt_epoch BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Monotonic attempt epoch incremented when a worker claims this execution',
    progress_percent DECIMAL(5,2) NOT NULL DEFAULT 0.00 COMMENT 'Bounded completion progress percentage (0.00..100.00)',
    rows_matched BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Total rows matched by the locked PK pre-selection step',
    rows_affected BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Total rows mutated by the committed DML execution',
    current_batch INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Current batch ordinal completed or in progress',
    external_job_ref VARCHAR(128) NULL COMMENT 'Optional external runner or online DDL job identifier',
    recovery_coords_json JSON NULL COMMENT 'Captured database recovery coordinates JSON (MySQL GTID/binlog pos, TiDB start_tso, PG WAL LSN)',
    signal_seq BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Monotonic operator control-signal sequence number',
    acked_signal_seq BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Highest control-signal sequence acknowledged by worker or runner',
    control_signal VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'none' COMMENT 'Latest operator control signal (none, pause, resume, cancel, approve_cutover, throttle_update)',
    control_params_json JSON NULL COMMENT 'Optional bounded JSON parameters accompanying control_signal',
    throttle_state_json JSON NULL COMMENT 'Optional observed throttling state telemetry JSON',
    reconciled_by_user_id BIGINT UNSIGNED NULL COMMENT 'Administrator users.id who reconciled an unknown execution',
    reconciled_at DATETIME(6) NULL COMMENT 'UTC timestamp when an unknown execution was reconciled',
    reconciliation_note VARCHAR(500) NULL COMMENT 'Mandatory operator reconciliation audit justification (10..500 chars)',
    error_code VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Controlled machine-readable failure or unknown classification code',
    error_summary VARCHAR(1000) NULL COMMENT 'Bounded sanitized failure or unknown summary (zero raw DSN or secret material)',
    started_at DATETIME(6) NULL COMMENT 'UTC timestamp when execution first began running',
    finished_at DATETIME(6) NULL COMMENT 'UTC timestamp when execution reached a proven or reconciled terminal state',
    version BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic optimistic state version incremented on every execution transition',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC admission timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_cse_key (execution_key),
    UNIQUE KEY uk_cse_change_request (change_request_id),
    UNIQUE KEY uk_cse_active_target_db (target_resource_id, active_lock_key),
    KEY idx_cse_status_created (status, created_at, id),
    KEY idx_cse_status_lease (status, lease_expires_at, id),
    KEY idx_cse_plan (plan_id),
    KEY idx_cse_precheck (precheck_id),
    KEY idx_cse_cred (exec_credential_id),
    KEY idx_cse_runner (runner_id),
    KEY idx_cse_initiated_by (initiated_by_user_id),
    KEY idx_cse_reconciled_by (reconciled_by_user_id),
    CONSTRAINT chk_cse_key CHECK (execution_key <> ''),
    CONSTRAINT chk_cse_canonical_db CHECK (canonical_db_key <> ''),
    CONSTRAINT chk_cse_status CHECK (status IN ('queued','running','paused','awaiting_cutover','succeeded','failed','cancelled','unknown','rolled_back')),
    CONSTRAINT chk_cse_engine CHECK (engine IN ('mysql','tidb','postgresql')),
    CONSTRAINT chk_cse_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl')),
    CONSTRAINT chk_cse_cred_policy_ver CHECK (exec_credential_policy_version >= 1),
    CONSTRAINT chk_cse_progress CHECK (progress_percent >= 0.00 AND progress_percent <= 100.00),
    CONSTRAINT chk_cse_signal CHECK (control_signal IN ('none','pause','resume','cancel','approve_cutover','throttle_update')),
    CONSTRAINT chk_cse_version CHECK (version >= 1),
    CONSTRAINT fk_cse_change_request FOREIGN KEY (change_request_id) REFERENCES change_requests(id) ON DELETE RESTRICT,
    CONSTRAINT fk_cse_plan FOREIGN KEY (plan_id) REFERENCES change_sql_execution_plans(id) ON DELETE RESTRICT,
    CONSTRAINT fk_cse_precheck FOREIGN KEY (precheck_id) REFERENCES change_sql_prechecks(id) ON DELETE RESTRICT,
    CONSTRAINT fk_cse_target_resource FOREIGN KEY (target_resource_id) REFERENCES resources(id) ON DELETE RESTRICT,
    CONSTRAINT fk_cse_exec_cred FOREIGN KEY (exec_credential_id) REFERENCES db_execution_credentials(id) ON DELETE RESTRICT,
    CONSTRAINT fk_cse_initiated_by FOREIGN KEY (initiated_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_cse_runner FOREIGN KEY (runner_id) REFERENCES db_ddl_runners(id) ON DELETE RESTRICT,
    CONSTRAINT fk_cse_reconciled_by FOREIGN KEY (reconciled_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='1:1 governed SQL execution ledger with InnoDB-enforced active/unknown per-database mutual exclusion and lease fencing';

CREATE TABLE IF NOT EXISTS change_sql_execution_steps (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate managed SQL execution step primary key',
    execution_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent change_sql_executions.id owning this step',
    step_ordinal INT UNSIGNED NOT NULL COMMENT '1-based ordered step index within the compiled execution plan',
    attempt_number INT UNSIGNED NOT NULL DEFAULT 1 COMMENT '1-based attempt counter for this step ordinal',
    step_kind VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Closed execution step kind (e.g. dml_single_tx)',
    status VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'pending' COMMENT 'Step lifecycle status',
    rows_matched BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Rows matched by this step',
    rows_affected BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Rows mutated by this step',
    telemetry_json JSON NULL COMMENT 'Optional sanitized step execution telemetry JSON (duration, batch count, coords)',
    error_code VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Controlled machine-readable step error classification',
    error_summary VARCHAR(500) NULL COMMENT 'Bounded sanitized step error summary',
    started_at DATETIME(6) NULL COMMENT 'UTC timestamp when this step began executing',
    finished_at DATETIME(6) NULL COMMENT 'UTC timestamp when this step reached a terminal state',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_cses_exec_step_attempt (execution_id, step_ordinal, attempt_number),
    KEY idx_cses_exec_status (execution_id, status, step_ordinal),
    CONSTRAINT chk_cses_ordinal CHECK (step_ordinal >= 1),
    CONSTRAINT chk_cses_attempt CHECK (attempt_number >= 1),
    CONSTRAINT chk_cses_kind CHECK (step_kind <> ''),
    CONSTRAINT chk_cses_status CHECK (status IN ('pending','running','succeeded','failed','cancelled','unknown','skipped')),
    CONSTRAINT fk_cses_execution FOREIGN KEY (execution_id) REFERENCES change_sql_executions(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Per-step execution audit telemetry and attempt tracking for managed SQL executions';

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v190_sql_exec_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v190_sql_exec_down()
BEGIN
    IF EXISTS (SELECT 1 FROM change_sql_execution_steps LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop change_sql_execution_steps while SQL execution step records exist';
    END IF;
    IF EXISTS (SELECT 1 FROM change_sql_executions LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop change_sql_executions while managed SQL execution records exist';
    END IF;
    IF EXISTS (SELECT 1 FROM change_requests WHERE approved_sql_execution_plan_id IS NOT NULL LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop change_requests.approved_sql_execution_plan_id while approved SQL execution plan links exist';
    END IF;
    IF EXISTS (SELECT 1 FROM change_requests WHERE execution_kind <> 'manual' LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop change_requests.execution_kind while managed_sql change requests exist';
    END IF;
    IF EXISTS (SELECT 1 FROM change_requests WHERE change_type = 'database_dml' LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot narrow change_requests.change_type while database_dml change requests exist';
    END IF;
    IF EXISTS (SELECT 1 FROM change_sql_execution_plans LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop change_sql_execution_plans while compiled SQL execution plans exist';
    END IF;
    IF EXISTS (SELECT 1 FROM db_ddl_runners LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop db_ddl_runners while DDL runner registrations exist';
    END IF;
    IF EXISTS (SELECT 1 FROM db_execution_credentials LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop db_execution_credentials while database execution credentials exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v190_sql_exec_down();
DROP PROCEDURE guard_v190_sql_exec_down;

DROP TABLE IF EXISTS change_sql_execution_steps;
DROP TABLE IF EXISTS change_sql_executions;
DROP TABLE IF EXISTS db_ddl_runners;

ALTER TABLE change_requests
    DROP FOREIGN KEY fk_cr_approved_sql_exec_plan,
    DROP CHECK chk_cr_execution_kind,
    DROP CHECK chk_cr_change_type,
    DROP INDEX idx_cr_approved_sql_exec_plan,
    DROP COLUMN approved_sql_execution_plan_id,
    DROP COLUMN execution_kind,
    MODIFY COLUMN change_type ENUM('deployment','config','database_ddl','infrastructure','runbook','other') NOT NULL COMMENT 'Closed operational change category';

DROP TABLE IF EXISTS change_sql_execution_plans;
DROP TABLE IF EXISTS db_execution_credentials;
