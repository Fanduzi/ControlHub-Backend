-- +goose Up
CREATE TABLE pg_execution_lock_checks (
  execution_id BIGINT UNSIGNED NOT NULL COMMENT 'Governed execution finalized in the same transaction',
  observed_at DATETIME(6) NULL COMMENT 'UTC clock_timestamp of an observed Lock wait; NULL for insufficient evidence',
  blocking_sessions INT UNSIGNED NULL COMMENT 'Distinct blocking session count reported for this execution',
  PRIMARY KEY (execution_id),
  CONSTRAINT chk_pg_lock_check_sample CHECK ((observed_at IS NULL) = (blocking_sessions IS NULL))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='Bounded owner-scoped PostgreSQL lock observations for non-production executions';

-- +goose Down
DROP PROCEDURE IF EXISTS guard_pg_execution_lock_checks_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_pg_execution_lock_checks_down()
BEGIN
  IF EXISTS (SELECT 1 FROM pg_execution_lock_checks LIMIT 1) THEN
    SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop recorded PostgreSQL lock evidence';
  END IF;
END;
-- +goose StatementEnd
CALL guard_pg_execution_lock_checks_down();
DROP PROCEDURE guard_pg_execution_lock_checks_down;
DROP TABLE pg_execution_lock_checks;
