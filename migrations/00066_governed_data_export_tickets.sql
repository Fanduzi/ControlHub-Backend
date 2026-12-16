-- +goose Up
-- Phase 6 (v1.12.0): Governed Asynchronous Data Export Tickets & Encrypted Ephemeral Artifacts.
-- Zero rows are auto-seeded so cross-version Up/Down/Up rollbacks stay clean.

CREATE TABLE IF NOT EXISTS data_export_requests (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate governed data export ticket primary key',
    target_resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Target database_instance CI resources.id',
    engine VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Target database engine family (mysql, tidb, postgresql)',
    database_name VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL COMMENT 'Target database name (exact binary collation matching disclosure policies)',
    schema_name VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL DEFAULT '' COMMENT 'Target schema name (required for PostgreSQL, empty for MySQL/TiDB)',
    statement_text MEDIUMTEXT NOT NULL COMMENT 'Approved single read-only SELECT statement text',
    statement_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Lowercase hex SHA-256 of canonical trimmed statement text',
    statement_preview VARCHAR(512) NOT NULL DEFAULT '' COMMENT 'Single-line truncated statement preview for list rendering',
    spec_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Lowercase hex SHA-256 pinning immutable export spec for anti-TOCTOU approval',
    format VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Export file format (csv or json for NDJSON)',
    max_rows INT UNSIGNED NOT NULL COMMENT 'Maximum rows permitted in this export ticket',
    masking_mode VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'redact_masked' COMMENT 'Disclosure masking mode applied to masked_no_copy columns',
    ttl_hours SMALLINT UNSIGNED NOT NULL DEFAULT 24 COMMENT 'Artifact retention TTL in hours after export completion (1..72)',
    max_downloads TINYINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Maximum requester download count before artifact consumption (1..5)',
    reason TEXT NOT NULL COMMENT 'Business justification supplied by requester',
    status VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'pending_approval' COMMENT 'Lifecycle state of the governed data export ticket',
    projected_columns_json JSON NULL COMMENT 'JSON array of projected output column names captured during preflight/execution',
    masked_columns_json JSON NULL COMMENT 'JSON array of output column names masked under disclosure policy',
    requester_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Submitting human operator users.id',
    reviewer_user_id BIGINT UNSIGNED NULL COMMENT 'Approving or rejecting admin users.id',
    decision_note VARCHAR(512) NOT NULL DEFAULT '' COMMENT 'Optional admin approval/rejection or cancellation note',
    approved_at DATETIME(6) NULL COMMENT 'UTC timestamp when approved',
    rejected_at DATETIME(6) NULL COMMENT 'UTC timestamp when rejected',
    cancelled_at DATETIME(6) NULL COMMENT 'UTC timestamp when cancelled',
    revoked_at DATETIME(6) NULL COMMENT 'UTC timestamp when revoked and artifact purged',
    started_at DATETIME(6) NULL COMMENT 'UTC timestamp when HA worker started executing the export',
    completed_at DATETIME(6) NULL COMMENT 'UTC timestamp when export execution finished or failed',
    expires_at DATETIME(6) NULL COMMENT 'UTC timestamp after which ready artifact expires and is purged',
    lease_owner VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Active HA worker replica lease owner while status=running',
    lease_expires_at DATETIME(6) NULL COMMENT 'UTC timestamp when running worker lease expires for stale reclaim',
    row_count BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Number of data rows exported into the archive',
    truncated TINYINT(1) NOT NULL DEFAULT 0 COMMENT '1 when target query returned more rows than max_rows',
    artifact_bytes BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Plaintext ZIP archive size in bytes',
    artifact_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Lowercase hex SHA-256 of the plaintext deterministic ZIP archive',
    download_count TINYINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Completed requester download count',
    last_downloaded_at DATETIME(6) NULL COMMENT 'UTC timestamp of most recent requester download',
    error_code VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '' COMMENT 'Controlled failure error code when status=failed',
    error_message VARCHAR(512) NOT NULL DEFAULT '' COMMENT 'Controlled client-safe failure summary (never raw driver/SQL text)',
    version INT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Optimistic concurrency version incremented on state transitions',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when ticket was submitted',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp of last ticket mutation',
    KEY idx_data_exp_status_created (status, created_at, id),
    KEY idx_data_exp_target_status (target_resource_id, status, id),
    KEY idx_data_exp_requester_created (requester_user_id, created_at, id),
    KEY idx_data_exp_status_expires (status, expires_at, id),
    KEY idx_data_exp_status_lease (status, lease_expires_at, id),
    CONSTRAINT chk_data_exp_engine CHECK (engine IN ('mysql','tidb','postgresql')),
    CONSTRAINT chk_data_exp_format CHECK (format IN ('csv','json')),
    CONSTRAINT chk_data_exp_max_rows CHECK (max_rows >= 1 AND max_rows <= 50000),
    CONSTRAINT chk_data_exp_masking_mode CHECK (masking_mode IN ('redact_masked')),
    CONSTRAINT chk_data_exp_ttl_hours CHECK (ttl_hours >= 1 AND ttl_hours <= 72),
    CONSTRAINT chk_data_exp_max_downloads CHECK (max_downloads >= 1 AND max_downloads <= 5),
    CONSTRAINT chk_data_exp_status CHECK (status IN ('pending_approval','approved','running','ready','consumed','rejected','cancelled','revoked','expired','failed')),
    CONSTRAINT chk_data_exp_truncated CHECK (truncated IN (0, 1)),
    CONSTRAINT fk_data_exp_target FOREIGN KEY (target_resource_id) REFERENCES resources(id) ON DELETE RESTRICT,
    CONSTRAINT fk_data_exp_requester FOREIGN KEY (requester_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_data_exp_reviewer FOREIGN KEY (reviewer_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Governed asynchronous read-only data export tickets with approval pinning, masking metadata, and bounded TTL/download lifecycle';

CREATE TABLE IF NOT EXISTS data_export_artifacts (
    export_id BIGINT UNSIGNED NOT NULL PRIMARY KEY COMMENT '1:1 owning data_export_requests.id',
    key_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Logical encryption key identifier used to seal ciphertext',
    ciphertext MEDIUMBLOB NOT NULL COMMENT 'AES-256-GCM encrypted deterministic ZIP archive sealed with export-bound AAD',
    artifact_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Lowercase hex SHA-256 of the plaintext ZIP archive bound into AAD',
    plaintext_bytes INT UNSIGNED NOT NULL COMMENT 'Plaintext ZIP archive byte length (capped at 12 MiB)',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when encrypted artifact was stored',
    CONSTRAINT chk_data_exp_art_bytes CHECK (plaintext_bytes >= 1 AND plaintext_bytes <= 12582912),
    CONSTRAINT fk_data_exp_art_request FOREIGN KEY (export_id) REFERENCES data_export_requests(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Ephemeral encrypted ZIP payloads for ready governed data export tickets; hard-deleted on consume, revoke, or expiry';

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v112_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v112_down()
BEGIN
    IF EXISTS (SELECT 1 FROM data_export_artifacts LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop data_export_artifacts while export artifact rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM data_export_requests LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop data_export_requests while export request rows exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v112_down();
DROP PROCEDURE guard_v112_down;

DROP TABLE IF EXISTS data_export_artifacts;
DROP TABLE IF EXISTS data_export_requests;
