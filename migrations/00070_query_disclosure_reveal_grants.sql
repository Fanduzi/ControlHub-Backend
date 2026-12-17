-- +goose Up
-- ControlHub v1.17.0: Temporary column-scoped plaintext reveal grants (disclosure_reveal)
-- on query_access_requests. Additive columns + per-kind duration/scope CHECK constraints
-- and composite active reveal lookup index. Zero rows auto-seeded.

ALTER TABLE query_access_requests
    DROP CHECK chk_qar_kind,
    DROP CHECK chk_qar_requested_duration,
    DROP CHECK chk_qar_approved_duration,
    ADD COLUMN schema_name VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL DEFAULT '' COMMENT 'Optional schema scope for column-level disclosure_reveal grants (empty for MySQL/TiDB)' AFTER database_name,
    ADD COLUMN object_name VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL DEFAULT '' COMMENT 'Target table or view name for disclosure_reveal grants' AFTER schema_name,
    ADD COLUMN column_name VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL DEFAULT '' COMMENT 'Target column name for disclosure_reveal grants' AFTER object_name,
    ADD CONSTRAINT chk_qar_kind CHECK (kind IN ('target_access', 'export_exception', 'disclosure_reveal')),
    ADD CONSTRAINT chk_qar_requested_duration CHECK (
        (kind = 'disclosure_reveal' AND requested_duration_minutes IN (15, 30, 60, 240))
        OR (kind IN ('target_access', 'export_exception') AND requested_duration_minutes IN (60, 240, 1440))
    ),
    ADD CONSTRAINT chk_qar_approved_duration CHECK (
        approved_duration_minutes IS NULL
        OR (kind = 'disclosure_reveal' AND approved_duration_minutes IN (15, 30, 60, 240) AND approved_duration_minutes <= requested_duration_minutes)
        OR (kind IN ('target_access', 'export_exception') AND approved_duration_minutes IN (60, 240, 1440) AND approved_duration_minutes <= requested_duration_minutes)
    ),
    ADD CONSTRAINT chk_qar_scope_by_kind CHECK (
        (kind = 'disclosure_reveal' AND database_name <> '' AND object_name <> '' AND column_name <> '')
        OR (kind IN ('target_access', 'export_exception') AND schema_name = '' AND object_name = '' AND column_name = '')
    ),
    ADD KEY idx_qar_reveal_active (requester_user_id, target_resource_id, kind, status, database_name, expires_at);

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v117_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v117_down()
BEGIN
    IF EXISTS (SELECT 1 FROM query_access_requests WHERE kind = 'disclosure_reveal' LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot roll back migration 00070 while disclosure_reveal rows exist in query_access_requests';
    END IF;
    IF EXISTS (
        SELECT 1 FROM query_access_requests
        WHERE schema_name <> ''
           OR object_name <> ''
           OR column_name <> ''
           OR requested_duration_minutes NOT IN (60, 240, 1440)
           OR (approved_duration_minutes IS NOT NULL AND approved_duration_minutes NOT IN (60, 240, 1440))
        LIMIT 1
    ) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot roll back migration 00070 while v1.17.0 column-scoped or short-duration query_access_requests rows exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v117_down();
DROP PROCEDURE guard_v117_down;

ALTER TABLE query_access_requests
    DROP KEY idx_qar_reveal_active,
    DROP CHECK chk_qar_scope_by_kind,
    DROP CHECK chk_qar_kind,
    DROP CHECK chk_qar_requested_duration,
    DROP CHECK chk_qar_approved_duration,
    DROP COLUMN column_name,
    DROP COLUMN object_name,
    DROP COLUMN schema_name,
    ADD CONSTRAINT chk_qar_kind CHECK (kind IN ('target_access', 'export_exception')),
    ADD CONSTRAINT chk_qar_requested_duration CHECK (requested_duration_minutes IN (60, 240, 1440)),
    ADD CONSTRAINT chk_qar_approved_duration CHECK (approved_duration_minutes IS NULL OR approved_duration_minutes IN (60, 240, 1440));
