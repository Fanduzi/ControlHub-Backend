-- +goose Up
CREATE TABLE IF NOT EXISTS governance_webhooks (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
    name VARCHAR(120) NOT NULL,
    url VARCHAR(512) NOT NULL,
    signing_secret_ciphertext TEXT NOT NULL,
    event_types JSON NOT NULL,
    is_active TINYINT(1) NOT NULL DEFAULT 1,
    created_by_user_id BIGINT UNSIGNED NOT NULL,
    created_at TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    last_delivery_at TIMESTAMP(6) NULL,
    last_delivery_status VARCHAR(32) NULL,
    last_delivery_code INT NULL,
    KEY idx_governance_webhooks_active (is_active, id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

-- +goose Down
DROP TABLE IF EXISTS governance_webhooks;
