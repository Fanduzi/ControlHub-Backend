-- +goose Up
-- ControlHub v1.14.0: Configurable per-environment SQL audit rule policies (environment_id = 0 for Global Default).

CREATE TABLE sql_audit_rule_policies (
    environment_id BIGINT UNSIGNED NOT NULL,
    rule_code VARCHAR(64) NOT NULL,
    enabled TINYINT(1) NOT NULL DEFAULT 1,
    severity ENUM('low', 'medium', 'high', 'critical') NOT NULL,
    threshold_int INT UNSIGNED NULL,
    updated_by_user_id BIGINT UNSIGNED NULL,
    updated_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
    PRIMARY KEY (environment_id, rule_code),
    KEY idx_sql_audit_rule_policies_updated (updated_at),
    CONSTRAINT fk_sql_audit_rule_policies_user FOREIGN KEY (updated_by_user_id) REFERENCES users (id) ON DELETE SET NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v114_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v114_down()
BEGIN
    IF EXISTS (SELECT 1 FROM sql_audit_rule_policies LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop sql_audit_rule_policies while policy override rows exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v114_down();
DROP PROCEDURE guard_v114_down;

DROP TABLE IF EXISTS sql_audit_rule_policies;
