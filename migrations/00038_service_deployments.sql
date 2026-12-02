-- +goose Up
CREATE TABLE service_deployments (
  id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT 'Internal receipt row identity',
  event_id VARBINARY(128) NOT NULL COMMENT 'Stable deployment event identity supplied by the release workflow',
  service_resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Service CI identity at deployment',
  environment_id BIGINT UNSIGNED NOT NULL COMMENT 'Explicit non-production environment at deployment',
  deployed_at DATETIME(6) NOT NULL COMMENT 'UTC completion time reported by the release workflow',
  source_url VARCHAR(255) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'GitHub commit that identifies the deployed source',
  actor_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Authenticated administrator who recorded the receipt',
  recorded_at DATETIME(6) NOT NULL COMMENT 'UTC receipt creation time',
  PRIMARY KEY (id),
  UNIQUE KEY uq_service_deployment_event (event_id),
  KEY ix_service_deployment_window (environment_id, service_resource_id, deployed_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='Completed non-production service deployment receipts';

-- +goose Down
DROP PROCEDURE IF EXISTS guard_service_deployments_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_service_deployments_down()
BEGIN
  IF EXISTS (SELECT 1 FROM service_deployments LIMIT 1) THEN
    SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop recorded service deployment receipts';
  END IF;
END;
-- +goose StatementEnd
CALL guard_service_deployments_down();
DROP PROCEDURE guard_service_deployments_down;
DROP TABLE service_deployments;
