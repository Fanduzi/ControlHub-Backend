-- +goose Up
CREATE TABLE personal_query_reservations (
  id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT 'One admission for an owned machine query',
  owner_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Personal token owner; application-owned integrity',
  admitted_window BIGINT NOT NULL COMMENT 'UTC epoch minute of admission',
  charged_window BIGINT NOT NULL COMMENT 'UTC epoch minute to which rows are charged',
  charged_rows INT UNSIGNED NOT NULL COMMENT 'Reserved maximum while in flight, actual released row count after settlement',
  settled BOOLEAN NOT NULL DEFAULT FALSE COMMENT 'Prevents duplicate settlement',
  PRIMARY KEY (id),
  KEY idx_personal_budget_admission (owner_user_id, admitted_window),
  KEY idx_personal_budget_delivery (owner_user_id, charged_window)
) ENGINE=InnoDB COMMENT='Durable per-owner query admission and row accounting';

-- +goose Down
-- Quiesce personal query entry before rollback. Active credentials must not
-- retain access without their budget across a downgrade to migration 33.
UPDATE machine_principal_credentials c JOIN machine_principals p ON p.id=c.machine_principal_id
   SET c.revoked_at=GREATEST(UTC_TIMESTAMP(6), c.created_at)
 WHERE p.owner_user_id IS NOT NULL AND c.revoked_at IS NULL;
DROP TABLE personal_query_reservations;
