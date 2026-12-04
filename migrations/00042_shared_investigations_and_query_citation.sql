-- +goose Up
ALTER TABLE service_investigation_runs
  ADD COLUMN visibility VARCHAR(16) NOT NULL DEFAULT 'personal' COMMENT 'Run visibility: personal (owner-only) or shared (readable by any authenticated operator)' AFTER owner_user_id,
  ADD CONSTRAINT chk_service_investigation_visibility CHECK (visibility IN ('personal', 'shared')),
  ADD KEY ix_investigation_visibility (visibility, id);

-- +goose Down
DROP PROCEDURE IF EXISTS guard_m12_shared_investigations_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_m12_shared_investigations_down()
BEGIN
  IF EXISTS (SELECT 1 FROM service_investigation_runs WHERE visibility = 'shared' LIMIT 1) THEN
    SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'shared service investigation runs must be reconciled before rollback';
  END IF;
END;
-- +goose StatementEnd
CALL guard_m12_shared_investigations_down();
DROP PROCEDURE guard_m12_shared_investigations_down;

ALTER TABLE service_investigation_runs
  DROP INDEX ix_investigation_visibility,
  DROP CHECK chk_service_investigation_visibility,
  DROP COLUMN visibility;
