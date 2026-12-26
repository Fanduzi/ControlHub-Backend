-- +goose Up
-- Phase 5 (v1.25.0 / Issue #439): Widen data_export_requests.chk_data_exp_format
-- to admit governed OOXML Excel (.xlsx) data exports alongside csv and json.
-- Zero rows are auto-seeded so cross-version Up/Down/Up rollbacks stay clean.

ALTER TABLE data_export_requests
    DROP CHECK chk_data_exp_format,
    ADD CONSTRAINT chk_data_exp_format CHECK (format IN ('csv', 'json', 'xlsx'));

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v125_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v125_down()
BEGIN
    IF EXISTS (SELECT 1 FROM data_export_requests WHERE format = 'xlsx' LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot downgrade 00077: data_export_requests contains xlsx rows';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v125_down();
DROP PROCEDURE guard_v125_down;

ALTER TABLE data_export_requests
    DROP CHECK chk_data_exp_format,
    ADD CONSTRAINT chk_data_exp_format CHECK (format IN ('csv', 'json'));
