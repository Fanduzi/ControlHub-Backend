-- +goose Up

ALTER TABLE change_requests
    ADD COLUMN actor_machine_principal_id BIGINT UNSIGNED NULL COMMENT 'Optional personal machine_principals.id that created this managed SQL draft',
    ADD KEY idx_cr_actor_machine (actor_machine_principal_id),
    ADD CONSTRAINT fk_cr_actor_machine FOREIGN KEY (actor_machine_principal_id) REFERENCES machine_principals(id) ON DELETE RESTRICT;

ALTER TABLE change_sql_prechecks
    ADD COLUMN actor_machine_principal_id BIGINT UNSIGNED NULL COMMENT 'Optional personal machine_principals.id that ran this SQL change precheck',
    ADD KEY idx_csp_actor_machine (actor_machine_principal_id),
    ADD CONSTRAINT fk_csp_actor_machine FOREIGN KEY (actor_machine_principal_id) REFERENCES machine_principals(id) ON DELETE RESTRICT;

ALTER TABLE query_access_requests
    ADD COLUMN actor_machine_principal_id BIGINT UNSIGNED NULL COMMENT 'Optional personal machine_principals.id that submitted this JIT query access request',
    ADD KEY idx_qar_actor_machine (actor_machine_principal_id),
    ADD CONSTRAINT fk_qar_actor_machine FOREIGN KEY (actor_machine_principal_id) REFERENCES machine_principals(id) ON DELETE RESTRICT;

CREATE TABLE IF NOT EXISTS sql_rollout_pipelines (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate SQL rollout pipeline primary key',
    name VARCHAR(128) NOT NULL COMMENT 'Human-readable rollout pipeline name unique per team',
    description VARCHAR(500) NOT NULL DEFAULT '' COMMENT 'Optional rollout pipeline operational description',
    owning_team_id BIGINT UNSIGNED NOT NULL COMMENT 'Team owning this rollout pipeline template',
    enabled TINYINT(1) NOT NULL DEFAULT 1 COMMENT '1 when new rollout runs may instantiate this pipeline',
    version INT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Optimistic concurrency version incremented on update',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator who created this pipeline',
    updated_by_user_id BIGINT UNSIGNED NULL COMMENT 'Operator who last updated this pipeline',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_srp_team_name (owning_team_id, name),
    KEY idx_srp_enabled_updated (enabled, updated_at, id),
    CONSTRAINT chk_srp_name CHECK (name <> ''),
    CONSTRAINT chk_srp_version CHECK (version >= 1),
    CONSTRAINT fk_srp_owning_team FOREIGN KEY (owning_team_id) REFERENCES teams(id) ON DELETE RESTRICT,
    CONSTRAINT fk_srp_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_srp_updated_by FOREIGN KEY (updated_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Reusable team-owned multi-stage SQL rollout pipeline templates';

CREATE TABLE IF NOT EXISTS sql_rollout_pipeline_stages (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate SQL rollout pipeline stage primary key',
    pipeline_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent sql_rollout_pipelines.id',
    stage_ordinal INT UNSIGNED NOT NULL COMMENT '1-based ordered stage index (1..10)',
    name VARCHAR(64) NOT NULL COMMENT 'Human-readable stage name (e.g. dev, staging, prod)',
    stage_mode VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'sequential' COMMENT 'Ordered target progression mode within this stage',
    require_stage_approval TINYINT(1) NOT NULL DEFAULT 1 COMMENT '1 when explicit human stage approval is required before execution',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    UNIQUE KEY uk_srps_pipeline_ord (pipeline_id, stage_ordinal),
    CONSTRAINT chk_srps_ordinal CHECK (stage_ordinal BETWEEN 1 AND 10),
    CONSTRAINT chk_srps_name CHECK (name <> ''),
    CONSTRAINT chk_srps_mode CHECK (stage_mode IN ('sequential','canary_then_rest')),
    CONSTRAINT fk_srps_pipeline FOREIGN KEY (pipeline_id) REFERENCES sql_rollout_pipelines(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Ordered stages belonging to a SQL rollout pipeline template';

CREATE TABLE IF NOT EXISTS sql_rollout_pipeline_stage_targets (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate SQL rollout pipeline stage target primary key',
    stage_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent sql_rollout_pipeline_stages.id',
    target_ordinal INT UNSIGNED NOT NULL COMMENT '1-based ordered target index within the stage (1..50)',
    target_resource_id BIGINT UNSIGNED NOT NULL COMMENT 'CMDB database_instance resources.id bound to this target slot',
    database_name VARCHAR(128) NOT NULL COMMENT 'Target database name for SQL execution',
    schema_name VARCHAR(128) NOT NULL DEFAULT '' COMMENT 'Optional PostgreSQL target schema name',
    canonical_db_key VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL COMMENT 'Canonical database/schema lock key preventing duplicate slots in one stage',
    exec_credential_id BIGINT UNSIGNED NOT NULL COMMENT 'Bound db_execution_credentials.id for this target',
    execution_mode VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Closed v1.9.0 SQL execution mode for this target',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    UNIQUE KEY uk_srpst_stage_ord (stage_id, target_ordinal),
    UNIQUE KEY uk_srpst_stage_target_db (stage_id, target_resource_id, canonical_db_key),
    KEY idx_srpst_resource (target_resource_id),
    KEY idx_srpst_exec_cred (exec_credential_id),
    CONSTRAINT chk_srpst_ordinal CHECK (target_ordinal BETWEEN 1 AND 50),
    CONSTRAINT chk_srpst_db_name CHECK (database_name <> ''),
    CONSTRAINT chk_srpst_canonical_key CHECK (canonical_db_key <> ''),
    CONSTRAINT chk_srpst_exec_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl')),
    CONSTRAINT fk_srpst_stage FOREIGN KEY (stage_id) REFERENCES sql_rollout_pipeline_stages(id) ON DELETE RESTRICT,
    CONSTRAINT fk_srpst_resource FOREIGN KEY (target_resource_id) REFERENCES resources(id) ON DELETE RESTRICT,
    CONSTRAINT fk_srpst_exec_cred FOREIGN KEY (exec_credential_id) REFERENCES db_execution_credentials(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Normalized target bindings per rollout pipeline stage with InnoDB ON DELETE RESTRICT referential integrity';

CREATE TABLE IF NOT EXISTS gitops_sql_integrations (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate GitOps SQL integration primary key',
    name VARCHAR(128) NOT NULL COMMENT 'Unique human-readable GitOps SQL integration name',
    integration_key VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Opaque URL key used in POST /api/v1/gitops-sql-webhooks/{integrationKey}',
    provider VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Closed CI/GitOps envelope provider (github_actions, gitlab_ci, generic)',
    repo_full_name VARCHAR(255) NOT NULL COMMENT 'Allowed Git repository full name (e.g. org/repo)',
    sql_path_prefix VARCHAR(255) NOT NULL DEFAULT 'migrations/' COMMENT 'Required normalized repository path prefix for .sql files',
    default_pipeline_id BIGINT UNSIGNED NULL COMMENT 'Optional default sql_rollout_pipelines.id suggested when adopting revisions',
    default_team_id BIGINT UNSIGNED NOT NULL COMMENT 'Team owning ingested GitOps SQL revisions',
    secret_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'SHA-256 digest of the inbound webhook secret for non-plaintext rotation auditing',
    secret_ciphertext TEXT NOT NULL COMMENT 'Vault-encrypted webhook signing secret (AAD gitops-sql-secret:<integration_key>)',
    secret_key_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Vault key ID protecting secret_ciphertext',
    status_token_ciphertext TEXT NULL COMMENT 'Optional Vault-encrypted commit status writeback token (AAD gitops-sql-status-token:<integration_key>)',
    status_token_key_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Vault key ID protecting status_token_ciphertext when set',
    allowed_status_api_base_url VARCHAR(512) NULL COMMENT 'Optional administrator-pinned HTTPS base URL for commit status writeback',
    enabled TINYINT(1) NOT NULL DEFAULT 1 COMMENT '1 when inbound webhooks are accepted for this integration',
    version INT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Optimistic concurrency version incremented on update or rotation',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Administrator who created this integration',
    rotated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp of latest secret creation or rotation',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_gsi_name (name),
    UNIQUE KEY uk_gsi_key (integration_key),
    KEY idx_gsi_team_enabled (default_team_id, enabled),
    KEY idx_gsi_pipeline (default_pipeline_id),
    CONSTRAINT chk_gsi_name CHECK (name <> ''),
    CONSTRAINT chk_gsi_key CHECK (integration_key <> ''),
    CONSTRAINT chk_gsi_provider CHECK (provider IN ('github_actions','gitlab_ci','generic')),
    CONSTRAINT chk_gsi_repo CHECK (repo_full_name <> ''),
    CONSTRAINT chk_gsi_prefix CHECK (sql_path_prefix <> ''),
    CONSTRAINT chk_gsi_version CHECK (version >= 1),
    CONSTRAINT chk_gsi_status_token_pair CHECK ((status_token_ciphertext IS NULL) = (status_token_key_id IS NULL)),
    CONSTRAINT fk_gsi_default_pipeline FOREIGN KEY (default_pipeline_id) REFERENCES sql_rollout_pipelines(id) ON DELETE RESTRICT,
    CONSTRAINT fk_gsi_default_team FOREIGN KEY (default_team_id) REFERENCES teams(id) ON DELETE RESTRICT,
    CONSTRAINT fk_gsi_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Vault-sealed (#10) GitOps SQL webhook integration definitions';

CREATE TABLE IF NOT EXISTS gitops_sql_revisions (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate GitOps SQL revision primary key',
    revision_key VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Opaque human-friendly revision identifier (e.g. GSR-2026-000001)',
    integration_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent gitops_sql_integrations.id that ingested this revision',
    owning_team_id BIGINT UNSIGNED NOT NULL COMMENT 'Team visibility scope for human review and adoption',
    default_pipeline_id BIGINT UNSIGNED NULL COMMENT 'Optional suggested sql_rollout_pipelines.id snapshotted at ingest time',
    status VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'pending_adoption' COMMENT 'Revision lifecycle state (pending_adoption, adopted, superseded, rejected)',
    git_repo VARCHAR(255) NOT NULL COMMENT 'Verified Git repository full name',
    git_branch VARCHAR(255) NOT NULL COMMENT 'Git branch name from signed CI/GitOps envelope',
    git_commit_sha VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT '40-64 char lowercase hex Git commit SHA',
    git_pr_number INT UNSIGNED NULL COMMENT 'Optional pull request / merge request number',
    git_pr_url VARCHAR(512) NULL COMMENT 'Optional sanitized HTTPS pull request URL',
    git_file_path VARCHAR(512) NOT NULL COMMENT 'Validated relative .sql file path under sql_path_prefix',
    sql_dialect VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'SQL dialect audited at ingest time (mysql or postgresql)',
    sql_text MEDIUMTEXT NOT NULL COMMENT 'Exact immutable SQL bytes submitted in the verified GitOps revision (<= 64 KiB)',
    sql_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Server-computed SHA-256 of exact sql_text bytes',
    lint_summary_json JSON NOT NULL COMMENT 'Sanitized static SQL lint findings summary JSON',
    external_audit_json JSON NULL COMMENT 'Optional sanitized DeltaScope Server audit summary JSON',
    status_writeback_state VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'skipped' COMMENT 'Commit status writeback outcome (skipped, succeeded, failed)',
    adopted_by_user_id BIGINT UNSIGNED NULL COMMENT 'Human operator who explicitly adopted this revision into a rollout run',
    adopted_at DATETIME(6) NULL COMMENT 'UTC timestamp when this revision was adopted',
    version INT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Optimistic concurrency version incremented on status transitions',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_gsr_key (revision_key),
    KEY idx_gsr_team_status (owning_team_id, status, created_at, id),
    KEY idx_gsr_integration_commit (integration_id, git_commit_sha, created_at),
    CONSTRAINT chk_gsr_key CHECK (revision_key <> ''),
    CONSTRAINT chk_gsr_status CHECK (status IN ('pending_adoption','adopted','superseded','rejected')),
    CONSTRAINT chk_gsr_dialect CHECK (sql_dialect IN ('mysql','postgresql')),
    CONSTRAINT chk_gsr_writeback CHECK (status_writeback_state IN ('skipped','succeeded','failed')),
    CONSTRAINT chk_gsr_version CHECK (version >= 1),
    CONSTRAINT fk_gsr_integration FOREIGN KEY (integration_id) REFERENCES gitops_sql_integrations(id) ON DELETE RESTRICT,
    CONSTRAINT fk_gsr_owning_team FOREIGN KEY (owning_team_id) REFERENCES teams(id) ON DELETE RESTRICT,
    CONSTRAINT fk_gsr_default_pipeline FOREIGN KEY (default_pipeline_id) REFERENCES sql_rollout_pipelines(id) ON DELETE RESTRICT,
    CONSTRAINT fk_gsr_adopted_by FOREIGN KEY (adopted_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Immutable verified GitOps SQL PR revisions awaiting explicit human adoption';

CREATE TABLE IF NOT EXISTS gitops_sql_deliveries (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate GitOps webhook delivery replay-guard primary key',
    integration_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent gitops_sql_integrations.id',
    delivery_id VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Provider delivery ID enforced unique per integration',
    payload_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'SHA-256 of raw verified request payload to detect conflicting delivery replay',
    revision_id BIGINT UNSIGNED NULL COMMENT 'Linked gitops_sql_revisions.id when delivery ingested a revision',
    outcome VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Delivery handling outcome (ingested, duplicate, rejected)',
    git_commit_sha VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '' COMMENT 'Git commit SHA metadata without storing raw SQL',
    git_pr_number INT UNSIGNED NULL COMMENT 'Optional PR number metadata',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC receipt timestamp',
    UNIQUE KEY uk_gsd_integration_delivery (integration_id, delivery_id),
    KEY idx_gsd_revision (revision_id),
    CONSTRAINT chk_gsd_delivery_id CHECK (delivery_id <> ''),
    CONSTRAINT chk_gsd_outcome CHECK (outcome IN ('ingested','duplicate','rejected')),
    CONSTRAINT fk_gsd_integration FOREIGN KEY (integration_id) REFERENCES gitops_sql_integrations(id) ON DELETE RESTRICT,
    CONSTRAINT fk_gsd_revision FOREIGN KEY (revision_id) REFERENCES gitops_sql_revisions(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Idempotent anti-replay ledger for inbound GitOps SQL webhook deliveries';

CREATE TABLE IF NOT EXISTS sql_rollout_runs (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate SQL rollout run primary key',
    run_key VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Opaque human-friendly rollout run identifier (e.g. ROL-2026-000001)',
    pipeline_id BIGINT UNSIGNED NOT NULL COMMENT 'Source sql_rollout_pipelines.id instantiated by this run',
    owning_team_id BIGINT UNSIGNED NOT NULL COMMENT 'Team visibility scope owning this rollout run',
    title VARCHAR(200) NOT NULL COMMENT 'Human-readable rollout title',
    description TEXT NOT NULL COMMENT 'Operational summary for this multi-stage rollout run',
    change_type VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Closed SQL change type (database_ddl or database_dml)',
    risk_level VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'medium' COMMENT 'Change risk classification (low, medium, high, critical)',
    sql_text MEDIUMTEXT NOT NULL COMMENT 'Exact immutable SQL bytes rolled out across all stages (<= 64 KiB)',
    sql_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'SHA-256 of exact sql_text bytes',
    source_kind VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'manual' COMMENT 'Origin of this rollout run (manual or gitops_pr)',
    gitops_revision_id BIGINT UNSIGNED NULL COMMENT 'Optional 1:1 linked gitops_sql_revisions.id when created via adoption',
    git_repo VARCHAR(255) NULL COMMENT 'Optional Git repository full name',
    git_branch VARCHAR(255) NULL COMMENT 'Optional Git branch name',
    git_commit_sha VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Optional Git commit SHA',
    git_pr_number INT UNSIGNED NULL COMMENT 'Optional Git PR number',
    git_pr_url VARCHAR(512) NULL COMMENT 'Optional sanitized HTTPS PR URL',
    git_file_path VARCHAR(512) NULL COMMENT 'Optional Git file path',
    status VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'draft' COMMENT 'Rollout lifecycle status (draft, in_progress, paused, completed, failed, cancelled)',
    current_stage_ordinal INT UNSIGNED NOT NULL DEFAULT 1 COMMENT '1-based active or next stage ordinal',
    stage_count INT UNSIGNED NOT NULL COMMENT 'Total number of snapshotted stages in this run (1..10)',
    paused_reason VARCHAR(500) NULL COMMENT 'Optional sanitized pause or fail-stop reason',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Authenticated human operator who created or adopted this run',
    version INT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Optimistic concurrency version incremented on state transitions',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_srr_key (run_key),
    UNIQUE KEY uk_srr_gitops_revision (gitops_revision_id),
    KEY idx_srr_team_status (owning_team_id, status, updated_at, id),
    KEY idx_srr_pipeline (pipeline_id),
    CONSTRAINT chk_srr_key CHECK (run_key <> ''),
    CONSTRAINT chk_srr_title CHECK (title <> ''),
    CONSTRAINT chk_srr_change_type CHECK (change_type IN ('database_ddl','database_dml')),
    CONSTRAINT chk_srr_risk_level CHECK (risk_level IN ('low','medium','high','critical')),
    CONSTRAINT chk_srr_source_kind CHECK (source_kind IN ('manual','gitops_pr')),
    CONSTRAINT chk_srr_status CHECK (status IN ('draft','in_progress','paused','completed','failed','cancelled')),
    CONSTRAINT chk_srr_stage_count CHECK (stage_count BETWEEN 1 AND 10),
    CONSTRAINT chk_srr_cur_stage CHECK (current_stage_ordinal >= 1 AND current_stage_ordinal <= stage_count),
    CONSTRAINT chk_srr_version CHECK (version >= 1),
    CONSTRAINT fk_srr_pipeline FOREIGN KEY (pipeline_id) REFERENCES sql_rollout_pipelines(id) ON DELETE RESTRICT,
    CONSTRAINT fk_srr_owning_team FOREIGN KEY (owning_team_id) REFERENCES teams(id) ON DELETE RESTRICT,
    CONSTRAINT fk_srr_gitops_revision FOREIGN KEY (gitops_revision_id) REFERENCES gitops_sql_revisions(id) ON DELETE RESTRICT,
    CONSTRAINT fk_srr_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Progressive multi-stage SQL rollout runs coordinating first-class v1.9.0 child change requests';

CREATE TABLE IF NOT EXISTS sql_rollout_run_targets (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate SQL rollout run target primary key',
    rollout_run_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent sql_rollout_runs.id',
    stage_ordinal INT UNSIGNED NOT NULL COMMENT '1-based stage ordinal snapshotted at run creation (1..10)',
    stage_name VARCHAR(64) NOT NULL COMMENT 'Stage name snapshotted at run creation',
    stage_mode VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Stage progression mode snapshotted at run creation (sequential or canary_then_rest)',
    target_ordinal INT UNSIGNED NOT NULL COMMENT '1-based target execution order within the stage (1..50)',
    target_resource_id BIGINT UNSIGNED NOT NULL COMMENT 'CMDB database_instance resources.id for this child target',
    database_name VARCHAR(128) NOT NULL COMMENT 'Target database name for SQL execution',
    schema_name VARCHAR(128) NOT NULL DEFAULT '' COMMENT 'Optional PostgreSQL target schema name',
    canonical_db_key VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL COMMENT 'Canonical database/schema lock key unique within each stage',
    exec_credential_id BIGINT UNSIGNED NOT NULL COMMENT 'Bound db_execution_credentials.id for this target',
    execution_mode VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Closed v1.9.0 SQL execution mode for this child target',
    change_request_id BIGINT UNSIGNED NOT NULL COMMENT '1:1 first-class governed managed_sql change_requests.id owned by this rollout target',
    canary_confirmed_by_user_id BIGINT UNSIGNED NULL COMMENT 'Operator who explicitly confirmed canary completion to advance remaining stage targets',
    canary_confirmed_at DATETIME(6) NULL COMMENT 'UTC timestamp when canary gate was confirmed',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_srrt_run_stage_ord (rollout_run_id, stage_ordinal, target_ordinal),
    UNIQUE KEY uk_srrt_run_stage_target_db (rollout_run_id, stage_ordinal, target_resource_id, canonical_db_key),
    UNIQUE KEY uk_srrt_change_request (change_request_id),
    KEY idx_srrt_resource (target_resource_id),
    KEY idx_srrt_exec_cred (exec_credential_id),
    CONSTRAINT chk_srrt_stage_ord CHECK (stage_ordinal BETWEEN 1 AND 10),
    CONSTRAINT chk_srrt_stage_name CHECK (stage_name <> ''),
    CONSTRAINT chk_srrt_stage_mode CHECK (stage_mode IN ('sequential','canary_then_rest')),
    CONSTRAINT chk_srrt_target_ord CHECK (target_ordinal BETWEEN 1 AND 50),
    CONSTRAINT chk_srrt_db_name CHECK (database_name <> ''),
    CONSTRAINT chk_srrt_canonical_key CHECK (canonical_db_key <> ''),
    CONSTRAINT chk_srrt_exec_mode CHECK (execution_mode IN ('dml_single_tx','dml_batched','mysql_instant','mysql_inplace','mysql_ghost','tidb_native_ddl','pg_safe_ddl')),
    CONSTRAINT fk_srrt_run FOREIGN KEY (rollout_run_id) REFERENCES sql_rollout_runs(id) ON DELETE RESTRICT,
    CONSTRAINT fk_srrt_resource FOREIGN KEY (target_resource_id) REFERENCES resources(id) ON DELETE RESTRICT,
    CONSTRAINT fk_srrt_exec_cred FOREIGN KEY (exec_credential_id) REFERENCES db_execution_credentials(id) ON DELETE RESTRICT,
    CONSTRAINT fk_srrt_change_request FOREIGN KEY (change_request_id) REFERENCES change_requests(id) ON DELETE RESTRICT,
    CONSTRAINT fk_srrt_canary_user FOREIGN KEY (canary_confirmed_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='1:1 ordered mapping from progressive rollout stage targets to first-class managed SQL change requests';

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v110_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v110_down()
BEGIN
    IF EXISTS (SELECT 1 FROM sql_rollout_run_targets LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop sql_rollout_run_targets while rollout target rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM sql_rollout_runs LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop sql_rollout_runs while rollout runs exist';
    END IF;
    IF EXISTS (SELECT 1 FROM gitops_sql_deliveries LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop gitops_sql_deliveries while delivery records exist';
    END IF;
    IF EXISTS (SELECT 1 FROM gitops_sql_revisions LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop gitops_sql_revisions while GitOps SQL revisions exist';
    END IF;
    IF EXISTS (SELECT 1 FROM gitops_sql_integrations LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop gitops_sql_integrations while GitOps SQL integrations exist';
    END IF;
    IF EXISTS (SELECT 1 FROM sql_rollout_pipeline_stage_targets LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop sql_rollout_pipeline_stage_targets while pipeline target rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM sql_rollout_pipeline_stages LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop sql_rollout_pipeline_stages while pipeline stage rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM sql_rollout_pipelines LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop sql_rollout_pipelines while rollout pipelines exist';
    END IF;
    IF EXISTS (SELECT 1 FROM query_access_requests WHERE actor_machine_principal_id IS NOT NULL LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop query_access_requests.actor_machine_principal_id while machine-attributed JIT requests exist';
    END IF;
    IF EXISTS (SELECT 1 FROM change_sql_prechecks WHERE actor_machine_principal_id IS NOT NULL LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop change_sql_prechecks.actor_machine_principal_id while machine-attributed SQL prechecks exist';
    END IF;
    IF EXISTS (SELECT 1 FROM change_requests WHERE actor_machine_principal_id IS NOT NULL LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop change_requests.actor_machine_principal_id while machine-attributed change drafts exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v110_down();
DROP PROCEDURE guard_v110_down;

DROP TABLE IF EXISTS sql_rollout_run_targets;
DROP TABLE IF EXISTS sql_rollout_runs;
DROP TABLE IF EXISTS gitops_sql_deliveries;
DROP TABLE IF EXISTS gitops_sql_revisions;
DROP TABLE IF EXISTS gitops_sql_integrations;
DROP TABLE IF EXISTS sql_rollout_pipeline_stage_targets;
DROP TABLE IF EXISTS sql_rollout_pipeline_stages;
DROP TABLE IF EXISTS sql_rollout_pipelines;

ALTER TABLE query_access_requests
    DROP FOREIGN KEY fk_qar_actor_machine,
    DROP INDEX idx_qar_actor_machine,
    DROP COLUMN actor_machine_principal_id;

ALTER TABLE change_sql_prechecks
    DROP FOREIGN KEY fk_csp_actor_machine,
    DROP INDEX idx_csp_actor_machine,
    DROP COLUMN actor_machine_principal_id;

ALTER TABLE change_requests
    DROP FOREIGN KEY fk_cr_actor_machine,
    DROP INDEX idx_cr_actor_machine,
    DROP COLUMN actor_machine_principal_id;
