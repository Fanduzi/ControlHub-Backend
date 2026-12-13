-- +goose Up
-- Phase 4 (v1.8.0 Wave 1): Database Diagnostics & Remediation Foundation (#393).
-- Zero rows are auto-seeded so cross-version Up/Down/Up rollbacks stay clean.

CREATE TABLE IF NOT EXISTS db_diagnostic_credentials (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate database diagnostic credential primary key',
    name VARCHAR(128) NOT NULL COMMENT 'Workspace-unique diagnostic credential display name',
    engine VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Target database engine family (mysql, tidb, postgresql)',
    credential_kind VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Least-privilege credential role (diagnostic_ro, remediation_kill)',
    secret_ref CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Random 32-hex immutable Vault AAD binding reference',
    dsn_ciphertext TEXT NOT NULL COMMENT 'Vault-sealed DSN ciphertext bound to AAD db-diag-cred:<credential_kind>:<secret_ref>',
    key_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Vault key identifier that sealed dsn_ciphertext',
    last_tested_at DATETIME(6) NULL COMMENT 'UTC timestamp of the most recent explicit connection/capability probe',
    last_test_flavor VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Detected database flavor from the latest probe (e.g. mysql_80, percona_84, mariadb)',
    last_test_version VARCHAR(128) NULL COMMENT 'Bounded sanitized server version string from the latest probe',
    last_capabilities_json JSON NULL COMMENT 'Latest read-only per-panel capability probe result JSON',
    version BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic optimistic concurrency version incremented on mutations',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Global administrator users.id who created this credential',
    updated_by_user_id BIGINT UNSIGNED NULL COMMENT 'Global administrator users.id who last updated this credential',
    rotated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when the encrypted DSN secret was last set or rotated',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_db_diag_creds_name (name),
    UNIQUE KEY uk_db_diag_creds_secret_ref (secret_ref),
    KEY idx_db_diag_creds_engine_kind (engine, credential_kind, id),
    KEY idx_db_diag_creds_created_by (created_by_user_id),
    KEY idx_db_diag_creds_updated_by (updated_by_user_id),
    CONSTRAINT chk_db_diag_creds_name CHECK (name <> ''),
    CONSTRAINT chk_db_diag_creds_engine CHECK (engine IN ('mysql','tidb','postgresql')),
    CONSTRAINT chk_db_diag_creds_kind CHECK (credential_kind IN ('diagnostic_ro','remediation_kill')),
    CONSTRAINT chk_db_diag_creds_secret_ref CHECK (CHAR_LENGTH(secret_ref) = 32),
    CONSTRAINT chk_db_diag_creds_key_id CHECK (key_id <> ''),
    CONSTRAINT fk_db_diag_creds_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_db_diag_creds_updated_by FOREIGN KEY (updated_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Vault-sealed least-privilege database diagnostics and remediation credentials (isolated from query workbench credentials)';

CREATE TABLE IF NOT EXISTS db_diagnostic_targets (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate database diagnostic target primary key',
    resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Bound active database_instance CI resources.id',
    target_generation BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic binding generation incremented on target endpoint or credential-identity rebind to isolate historical snapshots',
    engine VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Target database engine family (mysql, tidb, postgresql)',
    bound_host VARCHAR(255) NOT NULL COMMENT 'Pinned database_instance typed-profile host verified against live CMDB on every inspection',
    bound_port INT UNSIGNED NOT NULL COMMENT 'Pinned database_instance typed-profile port (1..65535) verified against live CMDB on every inspection',
    diag_credential_id BIGINT UNSIGNED NOT NULL COMMENT 'Required diagnostic_ro credential db_diagnostic_credentials.id',
    remediation_credential_id BIGINT UNSIGNED NULL COMMENT 'Optional remediation_kill credential db_diagnostic_credentials.id for Wave 2 governed kill actions',
    monitored_replica_resource_ids_json JSON NULL COMMENT 'Optional bounded JSON array of related replica database_instance resources.id',
    ticdc_config_json JSON NULL COMMENT 'Optional non-secret TiCDC changefeed monitoring configuration JSON',
    binlog_server_config_json JSON NULL COMMENT 'Optional non-secret BinlogServer monitoring configuration JSON',
    thresholds_json JSON NOT NULL COMMENT 'Validated warning and critical threshold configuration JSON for diagnostics status evaluation',
    auto_incident_enabled TINYINT(1) NOT NULL DEFAULT 0 COMMENT '1 when scheduled diagnostics sweeps may auto-open deduplicated incidents',
    enabled TINYINT(1) NOT NULL DEFAULT 1 COMMENT '1 when live diagnostics overview and scheduled sweeps are active for this target',
    version BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic optimistic concurrency version incremented on mutations',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Global administrator users.id who bound this diagnostic target',
    updated_by_user_id BIGINT UNSIGNED NULL COMMENT 'Global administrator users.id who last updated this diagnostic target',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_db_diag_targets_resource (resource_id),
    KEY idx_db_diag_targets_enabled (enabled, id),
    KEY idx_db_diag_targets_diag_cred (diag_credential_id),
    KEY idx_db_diag_targets_rem_cred (remediation_credential_id),
    KEY idx_db_diag_targets_created_by (created_by_user_id),
    KEY idx_db_diag_targets_updated_by (updated_by_user_id),
    CONSTRAINT chk_db_diag_targets_engine CHECK (engine IN ('mysql','tidb','postgresql')),
    CONSTRAINT chk_db_diag_targets_host CHECK (bound_host <> ''),
    CONSTRAINT chk_db_diag_targets_port CHECK (bound_port >= 1 AND bound_port <= 65535),
    CONSTRAINT chk_db_diag_targets_gen CHECK (target_generation >= 1),
    CONSTRAINT fk_db_diag_targets_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE RESTRICT,
    CONSTRAINT fk_db_diag_targets_diag_cred FOREIGN KEY (diag_credential_id) REFERENCES db_diagnostic_credentials(id) ON DELETE RESTRICT,
    CONSTRAINT fk_db_diag_targets_rem_cred FOREIGN KEY (remediation_credential_id) REFERENCES db_diagnostic_credentials(id) ON DELETE RESTRICT,
    CONSTRAINT fk_db_diag_targets_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_db_diag_targets_updated_by FOREIGN KEY (updated_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Host/port-pinned bindings from CMDB database_instance CIs to isolated database diagnostic credentials';

CREATE TABLE IF NOT EXISTS db_diagnostic_target_generations (
    resource_id BIGINT UNSIGNED NOT NULL PRIMARY KEY COMMENT 'CMDB database_instance CI resources.id owning monotonic diagnostic target generations',
    last_generation BIGINT UNSIGNED NOT NULL COMMENT 'Highest allocated target_generation for resource_id (survives target deletion to prevent history collision)',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp of the latest generation allocation',
    CONSTRAINT chk_db_diag_tgen_positive CHECK (last_generation >= 1),
    CONSTRAINT fk_db_diag_tgen_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Durable per-resource monotonic generation counter surviving target delete and recreate so historical snapshots and remediation records never collide';

CREATE TABLE IF NOT EXISTS db_diagnostic_snapshots (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate database diagnostic snapshot primary key',
    resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Target database_instance CI resources.id',
    target_generation BIGINT UNSIGNED NOT NULL COMMENT 'Target binding generation when this snapshot was captured (isolates history across rebinds)',
    engine VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Target database engine family (mysql, tidb, postgresql)',
    server_flavor VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Detected database flavor at capture time (e.g. mysql_80, percona_84, mariadb, unknown)',
    captured_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when this diagnostic snapshot was captured',
    status VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Evaluated overall diagnostic health status (healthy, warning, critical, unreachable)',
    active_sessions INT UNSIGNED NULL COMMENT 'Count of active database sessions; NULL when panel unavailable or denied',
    blocked_sessions INT UNSIGNED NULL COMMENT 'Count of lock-blocked sessions; NULL when panel unavailable or denied',
    max_lock_wait_ms BIGINT UNSIGNED NULL COMMENT 'Longest observed lock wait duration in milliseconds; NULL when unavailable or no waits observed',
    max_trx_age_sec INT UNSIGNED NULL COMMENT 'Age of the oldest open transaction in seconds; NULL when unavailable or none open',
    replication_lag_ms BIGINT NULL COMMENT 'Observed replication lag in milliseconds; NULL when standalone writer, stopped, or unknown',
    deadlock_delta INT UNSIGNED NULL COMMENT 'Deadlock counter delta or snapshot increment when measurable; NULL when disabled or unavailable',
    pg_xid_freeze_ratio_pct DECIMAL(6,2) NULL COMMENT 'PostgreSQL transaction ID wraparound ratio percentage (0.00..100.00); NULL for non-PG or unavailable',
    pg_inactive_slot_count INT UNSIGNED NULL COMMENT 'PostgreSQL inactive replication slot count; NULL for non-PG or unavailable',
    summary_json JSON NOT NULL COMMENT 'Bounded sanitized numeric/status diagnostic summary JSON (strictly zero raw SQL, literals, or row values)',
    error_code VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Controlled machine-readable error classification when status is unreachable or degraded',
    KEY idx_db_diag_snap_res_gen_time (resource_id, target_generation, captured_at, id),
    KEY idx_db_diag_snap_captured (captured_at, id),
    CONSTRAINT chk_db_diag_snap_engine CHECK (engine IN ('mysql','tidb','postgresql')),
    CONSTRAINT chk_db_diag_snap_status CHECK (status IN ('healthy','warning','critical','unreachable')),
    CONSTRAINT chk_db_diag_snap_gen CHECK (target_generation >= 1),
    CONSTRAINT fk_db_diag_snap_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Time-series database diagnostic metric snapshots scoped by resource_id and target_generation with nullable unknown metrics';

CREATE TABLE IF NOT EXISTS db_remediation_actions (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate governed database remediation action primary key',
    action_key VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Unique human-readable remediation action key (e.g. DBREM-...)',
    idempotency_key VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Caller-supplied idempotency key unique per actor_user_id',
    resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Target database_instance CI resources.id',
    target_generation BIGINT UNSIGNED NOT NULL COMMENT 'Pinned target binding generation verified before delivery',
    scope_environment_id BIGINT UNSIGNED NULL COMMENT 'Immutable denormalized target environment environments.id at action commit time',
    scope_owner_id BIGINT UNSIGNED NULL COMMENT 'Immutable denormalized target owner owners.id at action commit time',
    owning_team_id BIGINT UNSIGNED NULL COMMENT 'Optional immutable denormalized owning teams.id at action commit time',
    engine VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Target database engine family (mysql, tidb, postgresql)',
    action_kind VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Closed governed remediation action kind (kill query/connection or PG cancel/terminate)',
    target_session_ref VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Engine-native target session identifier (e.g. MySQL connection ID or PG PID)',
    observation_handle_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Lowercase 64-hex SHA-256 hash of the short-lived server-signed observation handle',
    fingerprint_json JSON NOT NULL COMMENT 'Non-SQL session identity fingerprint verified right before remediation delivery',
    reason VARCHAR(500) NOT NULL COMMENT 'Operator-supplied business justification for the remediation action',
    actor_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id who initiated the remediation action',
    step_up_proof_ref VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Opaque reference to the verified step-up TOTP or re-auth proof',
    status VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Remediation execution lifecycle status',
    outcome_code VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Controlled machine-readable remediation outcome code',
    outcome_summary VARCHAR(500) NOT NULL DEFAULT '' COMMENT 'Sanitized bounded remediation outcome summary (zero SQL or credentials)',
    linked_incident_id BIGINT UNSIGNED NULL COMMENT 'Optional correlated incidents.id linked to this remediation',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_db_rem_action_key (action_key),
    UNIQUE KEY uk_db_rem_actor_idem (actor_user_id, idempotency_key),
    KEY idx_db_rem_res_gen_created (resource_id, target_generation, created_at, id),
    KEY idx_db_rem_scope_created (scope_environment_id, scope_owner_id, owning_team_id, created_at, id),
    KEY idx_db_rem_status_created (status, created_at, id),
    KEY idx_db_rem_incident (linked_incident_id),
    KEY idx_db_rem_scope_owner (scope_owner_id),
    KEY idx_db_rem_owning_team (owning_team_id),
    CONSTRAINT chk_db_rem_action_key CHECK (action_key <> ''),
    CONSTRAINT chk_db_rem_idem_key CHECK (idempotency_key <> ''),
    CONSTRAINT chk_db_rem_engine CHECK (engine IN ('mysql','tidb','postgresql')),
    CONSTRAINT chk_db_rem_kind CHECK (action_kind IN ('mysql_kill_query','mysql_kill_connection','tidb_kill_query','tidb_kill_connection','pg_cancel_backend','pg_terminate_backend')),
    CONSTRAINT chk_db_rem_obs_sha CHECK (CHAR_LENGTH(observation_handle_sha256) = 64),
    CONSTRAINT chk_db_rem_reason CHECK (reason <> ''),
    CONSTRAINT chk_db_rem_status CHECK (status IN ('intent_committed','rejected_stale','delivered','observed_ended','not_found','failed','unknown')),
    CONSTRAINT chk_db_rem_gen CHECK (target_generation >= 1),
    CONSTRAINT fk_db_rem_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE RESTRICT,
    CONSTRAINT fk_db_rem_scope_env FOREIGN KEY (scope_environment_id) REFERENCES environments(id) ON DELETE RESTRICT,
    CONSTRAINT fk_db_rem_scope_owner FOREIGN KEY (scope_owner_id) REFERENCES owners(id) ON DELETE RESTRICT,
    CONSTRAINT fk_db_rem_owning_team FOREIGN KEY (owning_team_id) REFERENCES teams(id) ON DELETE RESTRICT,
    CONSTRAINT fk_db_rem_actor FOREIGN KEY (actor_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_db_rem_incident FOREIGN KEY (linked_incident_id) REFERENCES incidents(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Immutable audit-backed ledger of governed database session remediation actions (Wave 2 schema foundation)';

ALTER TABLE ops_scheduled_jobs
    DROP CHECK chk_sched_jobs_kind,
    ADD CONSTRAINT chk_sched_jobs_kind CHECK (job_kind IN ('active_health_probe','tls_cert_scan','expiry_radar_sweep','runbook_dry_run','db_diagnostics_sweep'));

ALTER TABLE ops_scheduled_job_runs
    DROP CHECK chk_sched_runs_kind,
    ADD CONSTRAINT chk_sched_runs_kind CHECK (job_kind IN ('active_health_probe','tls_cert_scan','expiry_radar_sweep','runbook_dry_run','db_diagnostics_sweep'));

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v180_db_diag_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v180_db_diag_down()
BEGIN
    IF EXISTS (SELECT 1 FROM db_remediation_actions LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop db_remediation_actions while database remediation action records exist';
    END IF;
    IF EXISTS (SELECT 1 FROM db_diagnostic_snapshots LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop db_diagnostic_snapshots while database diagnostic snapshots exist';
    END IF;
    IF EXISTS (SELECT 1 FROM db_diagnostic_targets LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop db_diagnostic_targets while database diagnostic targets exist';
    END IF;
    IF EXISTS (SELECT 1 FROM db_diagnostic_target_generations LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop db_diagnostic_target_generations while database diagnostic target generation records exist';
    END IF;
    IF EXISTS (SELECT 1 FROM db_diagnostic_credentials LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop db_diagnostic_credentials while database diagnostic credentials exist';
    END IF;
    IF EXISTS (SELECT 1 FROM ops_scheduled_job_runs WHERE job_kind = 'db_diagnostics_sweep' LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot narrow ops_scheduled_job_runs.job_kind while db_diagnostics_sweep runs exist';
    END IF;
    IF EXISTS (SELECT 1 FROM ops_scheduled_jobs WHERE job_kind = 'db_diagnostics_sweep' LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot narrow ops_scheduled_jobs.job_kind while db_diagnostics_sweep jobs exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v180_db_diag_down();
DROP PROCEDURE guard_v180_db_diag_down;

ALTER TABLE ops_scheduled_job_runs
    DROP CHECK chk_sched_runs_kind,
    ADD CONSTRAINT chk_sched_runs_kind CHECK (job_kind IN ('active_health_probe','tls_cert_scan','expiry_radar_sweep','runbook_dry_run'));

ALTER TABLE ops_scheduled_jobs
    DROP CHECK chk_sched_jobs_kind,
    ADD CONSTRAINT chk_sched_jobs_kind CHECK (job_kind IN ('active_health_probe','tls_cert_scan','expiry_radar_sweep','runbook_dry_run'));

DROP TABLE IF EXISTS db_remediation_actions;
DROP TABLE IF EXISTS db_diagnostic_snapshots;
DROP TABLE IF EXISTS db_diagnostic_targets;
DROP TABLE IF EXISTS db_diagnostic_target_generations;
DROP TABLE IF EXISTS db_diagnostic_credentials;
