-- +goose Up
-- Existing binary JSON rows retain the evidence MySQL can still render.
UPDATE service_investigation_runs
SET evidence = JSON_REMOVE(evidence, '$.service.captureToken')
WHERE JSON_CONTAINS_PATH(evidence, 'one', '$.service.captureToken');

ALTER TABLE service_investigation_runs
  MODIFY evidence LONGTEXT CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL
    COMMENT 'Exact UTF-8 JSON of the service, deployment, dependencies, latency samples and linked evidence at capture',
  ADD CONSTRAINT chk_investigation_capture_json CHECK (JSON_VALID(evidence)),
  ADD CONSTRAINT chk_investigation_capture_no_token CHECK (JSON_CONTAINS_PATH(evidence, 'one', '$.service.captureToken') = 0);

-- +goose Down
-- Conversion back to native JSON can round recorded latency samples.
DROP PROCEDURE IF EXISTS guard_investigation_capture_json_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_investigation_capture_json_down()
BEGIN
  IF EXISTS (SELECT 1 FROM service_investigation_runs LIMIT 1) THEN
    SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot convert saved investigation samples to native JSON';
  END IF;
END;
-- +goose StatementEnd
CALL guard_investigation_capture_json_down();
DROP PROCEDURE guard_investigation_capture_json_down;
ALTER TABLE service_investigation_runs
  DROP CHECK chk_investigation_capture_no_token,
  DROP CHECK chk_investigation_capture_json,
  MODIFY evidence JSON NOT NULL COMMENT 'Bounded service, deployment, dependency and latency evidence at capture';
