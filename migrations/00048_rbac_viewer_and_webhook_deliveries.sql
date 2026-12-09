-- +goose Up
INSERT IGNORE INTO roles (name, description)
VALUES ('viewer', 'Read-only inventory, topology, and governed query observer');

ALTER TABLE governance_webhooks
    ADD COLUMN payload_format VARCHAR(32) NOT NULL DEFAULT 'controlhub' COMMENT 'Outbound payload format: controlhub, slack, feishu, or dingtalk' AFTER event_types;

CREATE TABLE IF NOT EXISTS governance_webhook_deliveries (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate primary key',
    webhook_id BIGINT UNSIGNED NOT NULL COMMENT 'Owning governance_webhooks.id',
    delivery_uuid VARCHAR(64) NOT NULL COMMENT 'Unique delivery identifier sent in X-ControlHub-Delivery-Id header',
    event_type VARCHAR(64) NOT NULL COMMENT 'Governance event type delivered',
    payload_format VARCHAR(32) NOT NULL COMMENT 'Outbound payload format: controlhub, slack, feishu, or dingtalk',
    status VARCHAR(32) NOT NULL COMMENT 'Terminal delivery status: succeeded or failed',
    http_status INT NULL COMMENT 'HTTP response status code from destination, or NULL on network/SSRF failure',
    attempts INT NOT NULL DEFAULT 1 COMMENT 'Total delivery attempts performed before terminal outcome',
    error_summary VARCHAR(512) NOT NULL DEFAULT '' COMMENT 'Bounded non-secret error code or summary when delivery failed',
    payload_json TEXT NOT NULL COMMENT 'Sanitized transmitted JSON payload retained for inspection and replay (never signing secret or DSN)',
    replayed_from_id BIGINT UNSIGNED NULL COMMENT 'Original governance_webhook_deliveries.id when created by manual replay',
    created_at TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when delivery started',
    completed_at TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when terminal delivery outcome completed',
    KEY idx_webhook_deliveries_webhook_id (webhook_id, id DESC)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Persistent delivery history and manual replay log for outbound governance webhooks';

-- +goose Down
DROP TABLE IF EXISTS governance_webhook_deliveries;
ALTER TABLE governance_webhooks DROP COLUMN payload_format;
DELETE FROM roles WHERE name = 'viewer' AND id NOT IN (SELECT role_id FROM users);
