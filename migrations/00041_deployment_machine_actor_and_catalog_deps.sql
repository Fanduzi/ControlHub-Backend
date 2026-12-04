-- +goose Up
ALTER TABLE machine_principal_credentials
  DROP CHECK chk_machine_principal_credentials_scopes,
  ADD CONSTRAINT chk_machine_principal_credentials_scopes CHECK (JSON_TYPE(scopes) = 'ARRAY' AND JSON_LENGTH(scopes) BETWEEN 1 AND 8);

ALTER TABLE service_deployments
  MODIFY COLUMN actor_user_id BIGINT UNSIGNED NULL COMMENT 'Authenticated administrator who recorded the receipt; mutually exclusive with actor_machine_principal_id',
  ADD COLUMN actor_machine_principal_id BIGINT UNSIGNED NULL COMMENT 'Release machine principal that recorded the receipt; mutually exclusive with actor_user_id' AFTER actor_user_id,
  ADD CONSTRAINT chk_service_deployment_actor CHECK ((actor_user_id IS NOT NULL) <> (actor_machine_principal_id IS NOT NULL));

CREATE TABLE git_service_catalog_dependencies (
  machine_principal_id BIGINT UNSIGNED NOT NULL COMMENT 'Dedicated collector principal that declared this dependency',
  resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Service CI resource ID',
  dependency_resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Declared same-environment target CI resource ID',
  managed_relation_id BIGINT UNSIGNED NULL COMMENT 'Immutable ID of the depends_on relation created by this collector; NULL when an existing manual edge was preserved',
  PRIMARY KEY (machine_principal_id, dependency_resource_id),
  KEY ix_git_catalog_deps_resource (resource_id, dependency_resource_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Multi-dependency declarations managed by a Git service catalog collector';

INSERT IGNORE INTO git_service_catalog_dependencies
  (machine_principal_id, resource_id, dependency_resource_id, managed_relation_id)
SELECT machine_principal_id, resource_id, database_resource_id, managed_relation_id
  FROM git_service_catalog
 WHERE resource_id IS NOT NULL AND database_resource_id IS NOT NULL;

-- +goose Down
DROP PROCEDURE IF EXISTS guard_m12_deployment_catalog_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_m12_deployment_catalog_down()
BEGIN
  IF EXISTS (SELECT 1 FROM machine_principal_credentials WHERE JSON_LENGTH(scopes) > 7 LIMIT 1) THEN
    SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'machine credentials with 8 scopes must be rotated before rollback';
  END IF;
  IF EXISTS (SELECT 1 FROM service_deployments WHERE actor_machine_principal_id IS NOT NULL LIMIT 1) THEN
    SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'machine-recorded service deployment receipts must be reconciled before rollback';
  END IF;
  IF EXISTS (
    SELECT 1
      FROM git_service_catalog_dependencies d
      LEFT JOIN git_service_catalog c
        ON c.machine_principal_id = d.machine_principal_id
       AND c.database_resource_id = d.dependency_resource_id
     WHERE c.machine_principal_id IS NULL
     LIMIT 1
  ) THEN
    SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'multi-dependency git service catalog state must be reconciled before rollback';
  END IF;
END;
-- +goose StatementEnd
CALL guard_m12_deployment_catalog_down();
DROP PROCEDURE guard_m12_deployment_catalog_down;

DROP TABLE git_service_catalog_dependencies;

ALTER TABLE service_deployments
  DROP CHECK chk_service_deployment_actor,
  DROP COLUMN actor_machine_principal_id,
  MODIFY COLUMN actor_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Authenticated administrator who recorded the receipt';

ALTER TABLE machine_principal_credentials
  DROP CHECK chk_machine_principal_credentials_scopes,
  ADD CONSTRAINT chk_machine_principal_credentials_scopes CHECK (JSON_TYPE(scopes) = 'ARRAY' AND JSON_LENGTH(scopes) BETWEEN 1 AND 7);
