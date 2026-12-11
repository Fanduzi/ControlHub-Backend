-- +goose Up
-- Compliance evidence export ledger recording immutable SHA-256 checksums,
-- bounded parameters, and actor attribution for SOC2 / ISO27001 audit packs (ADR-2 / C-W1-P0-1).
CREATE TABLE IF NOT EXISTS compliance_evidence_exports (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate compliance evidence export primary key',
    export_key VARCHAR(40) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Stable server-generated export identifier (e.g. CEP-YYYYMMDD-<hex>)',
    exported_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Global administrator users.id who generated this evidence pack',
    window_from DATETIME(6) NOT NULL COMMENT 'Inclusive UTC start timestamp of the exported evidence window',
    window_to DATETIME(6) NOT NULL COMMENT 'Exclusive UTC end timestamp of the exported evidence window',
    artifacts_json JSON NOT NULL COMMENT 'Closed allowlist JSON array of artifact names included in this evidence pack',
    max_rows_per_artifact INT UNSIGNED NOT NULL COMMENT 'Per-artifact row cap applied during evidence pack assembly (1..10000)',
    total_rows BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Total exported data rows across all tabular artifacts in this evidence pack',
    truncated TINYINT(1) NOT NULL DEFAULT 0 COMMENT '1 when at least one artifact hit max_rows_per_artifact',
    archive_bytes BIGINT UNSIGNED NOT NULL COMMENT 'Exact byte length of the generated deterministic ZIP archive (<= 12 MiB)',
    manifest_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Lowercase hex SHA-256 digest of manifest.json inside the archive',
    archive_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Lowercase hex SHA-256 digest of the exact deterministic ZIP bytes',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC evidence pack generation timestamp',
    UNIQUE KEY uk_compliance_exports_key (export_key),
    KEY idx_compliance_exports_created (created_at, id),
    KEY idx_compliance_exports_actor (exported_by_user_id, created_at),
    CONSTRAINT fk_compliance_exports_actor FOREIGN KEY (exported_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT chk_compliance_exports_key CHECK (export_key <> ''),
    CONSTRAINT chk_compliance_exports_window CHECK (window_to > window_from),
    CONSTRAINT chk_compliance_exports_max_rows CHECK (max_rows_per_artifact >= 1 AND max_rows_per_artifact <= 10000),
    CONSTRAINT chk_compliance_exports_manifest_sha CHECK (CHAR_LENGTH(manifest_sha256) = 64),
    CONSTRAINT chk_compliance_exports_archive_sha CHECK (CHAR_LENGTH(archive_sha256) = 64)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Immutable ledger of exported SOC2/ISO27001 compliance evidence packs and their SHA-256 integrity digests';

-- Time-leading indexes preventing full table scans during 90-day compliance evidence pack assembly.
ALTER TABLE query_executions
    ADD KEY idx_query_executions_created (created_at, id);

ALTER TABLE query_access_requests
    ADD KEY idx_qar_created (created_at, id);

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v150_compliance_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v150_compliance_down()
BEGIN
    IF EXISTS (SELECT 1 FROM compliance_evidence_exports LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop compliance_evidence_exports while evidence export records exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v150_compliance_down();
DROP PROCEDURE guard_v150_compliance_down;

ALTER TABLE query_access_requests
    DROP INDEX idx_qar_created;

ALTER TABLE query_executions
    DROP INDEX idx_query_executions_created;

DROP TABLE IF EXISTS compliance_evidence_exports;
