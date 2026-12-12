-- +goose Up
-- Phase 3 (v1.7.0): SQL Change Prechecks (Immutable Evidence) and Governed Team SQL Snippet Library (ADR-3 / ADR-5 / W1-P0-1).
-- Zero rows are auto-seeded so cross-version Up/Down/Up rollbacks stay clean.

CREATE TABLE IF NOT EXISTS change_sql_prechecks (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate immutable SQL change precheck evidence primary key',
    change_request_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent change_requests.id that owns this immutable precheck evidence row',
    change_spec_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Lowercase 64-hex SHA-256 snapshot of change_requests.spec_sha256 at precheck creation',
    engine VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'SQL dialect engine linted (mysql or postgresql)',
    target_resource_id BIGINT UNSIGNED NULL COMMENT 'Optional target database resources.id inspected read-only for live impact (NULL for lint-only)',
    target_environment_tier VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Immutable environment tier snapshot of target_resource_id at precheck runtime',
    database_name VARCHAR(128) NOT NULL DEFAULT '' COMMENT 'Optional target database name inspected during live impact precheck',
    schema_name VARCHAR(128) NOT NULL DEFAULT '' COMMENT 'Optional target PostgreSQL schema name inspected during live impact precheck',
    sql_text MEDIUMTEXT NOT NULL COMMENT 'Immutable SQL script text submitted for precheck (application-bounded <= 64 KiB)',
    sql_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Lowercase 64-hex SHA-256 digest of sql_text',
    statement_count INT UNSIGNED NOT NULL COMMENT 'Number of SQL statements parsed in sql_text (1..50)',
    risk_level ENUM('low','medium','high','critical') NOT NULL COMMENT 'Overall aggregated precheck risk level',
    has_critical_findings TINYINT(1) NOT NULL DEFAULT 0 COMMENT '1 when one or more findings have severity=critical (triggers admin acknowledgement approval gate)',
    findings_truncated TINYINT(1) NOT NULL DEFAULT 0 COMMENT '1 when findings exceeded the bounded 64-finding storage cap',
    findings_json JSON NOT NULL COMMENT 'Bounded JSON array of structured SQLPrecheckFinding entries',
    live_check_status ENUM('not_requested','succeeded','skipped_unsupported','failed_target') NOT NULL DEFAULT 'not_requested' COMMENT 'Outcome of optional Tier A/B read-only live target impact inspection',
    impact_json JSON NULL COMMENT 'Optional sanitized Tier A table metadata and Tier B EXPLAIN plan summary JSON (zero raw literals or secrets)',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id who attached this immutable precheck',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when this immutable precheck was persisted',
    KEY idx_csp_change_id (change_request_id, id),
    KEY idx_csp_change_created (change_request_id, created_at, id),
    KEY idx_csp_change_sha (change_request_id, sql_sha256),
    KEY idx_csp_target (target_resource_id),
    CONSTRAINT chk_csp_engine CHECK (engine IN ('mysql','postgresql')),
    CONSTRAINT chk_csp_spec_sha CHECK (CHAR_LENGTH(change_spec_sha256) = 64),
    CONSTRAINT chk_csp_sql_sha CHECK (CHAR_LENGTH(sql_sha256) = 64),
    CONSTRAINT chk_csp_stmt_count CHECK (statement_count >= 1 AND statement_count <= 50),
    CONSTRAINT fk_csp_change_request FOREIGN KEY (change_request_id) REFERENCES change_requests(id) ON DELETE RESTRICT,
    CONSTRAINT fk_csp_target_resource FOREIGN KEY (target_resource_id) REFERENCES resources(id) ON DELETE RESTRICT,
    CONSTRAINT fk_csp_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Append-only immutable SQL lint and read-only target impact precheck evidence attached to governed change requests';

ALTER TABLE change_requests
    ADD COLUMN approved_sql_precheck_id BIGINT UNSIGNED NULL
        COMMENT 'Optional latest change_sql_prechecks.id verified and bound at approval time'
        AFTER spec_sha256,
    ADD KEY idx_cr_approved_sql_precheck (approved_sql_precheck_id),
    ADD CONSTRAINT fk_cr_approved_sql_precheck
        FOREIGN KEY (approved_sql_precheck_id) REFERENCES change_sql_prechecks(id) ON DELETE RESTRICT;

CREATE TABLE IF NOT EXISTS team_sql_snippets (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate governed team SQL snippet primary key',
    name VARCHAR(120) NOT NULL COMMENT 'Scope-unique governed SQL snippet display name',
    description VARCHAR(500) NOT NULL DEFAULT '' COMMENT 'Optional plain-text snippet description',
    engine_type VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Target SQL engine dialect (mysql, postgresql, tidb, clickhouse)',
    statement TEXT NOT NULL COMMENT 'AST-validated read-only SELECT snippet text (application-bounded <= 16 KiB)',
    tags_json JSON NOT NULL COMMENT 'Bounded JSON array of 0..8 normalized lowercase ASCII tag slugs',
    is_global TINYINT(1) NOT NULL DEFAULT 0 COMMENT '1 for global workspace snippets (global-admin-only write); 0 for team-scoped snippets',
    owning_team_id BIGINT UNSIGNED NULL COMMENT 'Owning teams.id for team-scoped snippets (NULL when is_global=1)',
    scope_environment_id BIGINT UNSIGNED NULL COMMENT 'Optional denormalized environments.id scope binding (NULL when unscoped by environment or global)',
    scope_owner_id BIGINT UNSIGNED NULL COMMENT 'Optional denormalized owners.id scope binding (NULL when unscoped by owner or global)',
    scope_uniqueness_key BIGINT UNSIGNED GENERATED ALWAYS AS (COALESCE(owning_team_id, 0)) STORED COMMENT 'Derived uniqueness scope key (0 for global, owning_team_id for team-scoped) preventing MySQL NULL!=NULL duplicate global snippet names',
    version BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic optimistic concurrency version incremented on updates',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id who created this snippet',
    updated_by_user_id BIGINT UNSIGNED NULL COMMENT 'Operator users.id who last updated this snippet',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_team_snippets_scope_name (scope_uniqueness_key, engine_type, name),
    KEY idx_team_snippets_scope (is_global, scope_environment_id, scope_owner_id, owning_team_id, id),
    KEY idx_team_snippets_engine_updated (engine_type, updated_at, id),
    CONSTRAINT chk_team_snippets_engine CHECK (engine_type IN ('mysql','postgresql','tidb','clickhouse')),
    CONSTRAINT chk_team_snippets_scope CHECK ((is_global = 1 AND owning_team_id IS NULL AND scope_environment_id IS NULL AND scope_owner_id IS NULL) OR (is_global = 0 AND owning_team_id IS NOT NULL)),
    CONSTRAINT chk_team_snippets_name CHECK (name <> ''),
    CONSTRAINT fk_team_snippets_team FOREIGN KEY (owning_team_id) REFERENCES teams(id) ON DELETE RESTRICT,
    CONSTRAINT fk_team_snippets_env FOREIGN KEY (scope_environment_id) REFERENCES environments(id) ON DELETE RESTRICT,
    CONSTRAINT fk_team_snippets_owner FOREIGN KEY (scope_owner_id) REFERENCES owners(id) ON DELETE RESTRICT,
    CONSTRAINT fk_team_snippets_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_team_snippets_updated_by FOREIGN KEY (updated_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Cross-target governed team and global read-only SQL snippet library for the Query Workbench';

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v170_phase3_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v170_phase3_down()
BEGIN
    IF EXISTS (SELECT 1 FROM change_requests WHERE approved_sql_precheck_id IS NOT NULL LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop change_requests.approved_sql_precheck_id while approved SQL precheck links exist';
    END IF;
    IF EXISTS (SELECT 1 FROM change_sql_prechecks LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop change_sql_prechecks while SQL change precheck evidence exists';
    END IF;
    IF EXISTS (SELECT 1 FROM team_sql_snippets LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop team_sql_snippets while team SQL snippets exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v170_phase3_down();
DROP PROCEDURE guard_v170_phase3_down;

ALTER TABLE change_requests
    DROP FOREIGN KEY fk_cr_approved_sql_precheck,
    DROP INDEX idx_cr_approved_sql_precheck,
    DROP COLUMN approved_sql_precheck_id;

DROP TABLE IF EXISTS change_sql_prechecks;
DROP TABLE IF EXISTS team_sql_snippets;
