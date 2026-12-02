-- +goose Up
CREATE TABLE git_service_catalog (
  machine_principal_id BIGINT UNSIGNED NOT NULL COMMENT 'Dedicated collector principal for the Git source',
  resource_id BIGINT UNSIGNED NULL COMMENT 'CI adopted by exact external identity, or created by the first complete declaration',
  declared_team VARCHAR(80) NOT NULL DEFAULT '' COMMENT 'Last team declared by the source, separate from the effective inventory owner',
  revision VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '' COMMENT 'Commit containing the last applied present declaration',
  database_resource_id BIGINT UNSIGNED NULL COMMENT 'Last declared dependency resolved by exact external identity',
  managed_relation_id BIGINT UNSIGNED NULL COMMENT 'Immutable ID of the relation created by this source, never an adopted manual edge',
  last_attempt_id BIGINT UNSIGNED NOT NULL COMMENT 'Last accepted scan ledger entry',
  last_success_id BIGINT UNSIGNED NULL COMMENT 'Last scan that applied a present declaration',
  PRIMARY KEY (machine_principal_id),
  UNIQUE KEY uq_git_service_catalog_resource (resource_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Current declaration and scan references for the trusted service catalog source';

-- +goose Down
DROP PROCEDURE IF EXISTS guard_git_service_catalog_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_git_service_catalog_down()
BEGIN
  IF EXISTS (SELECT 1 FROM git_service_catalog LIMIT 1) THEN
    SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'git service catalog source evidence must be reconciled before rollback';
  END IF;
END;
-- +goose StatementEnd
CALL guard_git_service_catalog_down();
DROP PROCEDURE guard_git_service_catalog_down;
DROP TABLE git_service_catalog;
