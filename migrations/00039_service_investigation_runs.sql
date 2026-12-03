-- +goose Up
CREATE TABLE service_investigation_runs (
  id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT 'Immutable investigation run identity',
  service_resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Service CI investigated',
  environment_id BIGINT UNSIGNED NOT NULL COMMENT 'Non-production environment at capture',
  owner_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Authenticated owner of the investigation',
  parent_run_id BIGINT UNSIGNED NULL COMMENT 'Prior run explicitly sampled again',
  execution_id BIGINT UNSIGNED NULL COMMENT 'Optional owned PostgreSQL lock evidence reference',
  conclusion VARCHAR(2000) NOT NULL COMMENT 'Conclusion written by the investigation owner',
  evidence JSON NOT NULL COMMENT 'Bounded service, deployment, dependency and latency evidence at capture',
  captured_at DATETIME(6) NOT NULL COMMENT 'UTC time the run was saved',
  PRIMARY KEY (id),
  KEY ix_investigation_owner_service (owner_user_id, service_resource_id, environment_id, id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='Owner-scoped immutable non-production service investigation runs';

-- +goose Down
DROP PROCEDURE IF EXISTS guard_service_investigation_runs_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_service_investigation_runs_down()
BEGIN
  IF EXISTS (SELECT 1 FROM service_investigation_runs LIMIT 1) THEN
    SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop saved service investigation evidence';
  END IF;
END;
-- +goose StatementEnd
CALL guard_service_investigation_runs_down();
DROP PROCEDURE guard_service_investigation_runs_down;
DROP TABLE service_investigation_runs;
