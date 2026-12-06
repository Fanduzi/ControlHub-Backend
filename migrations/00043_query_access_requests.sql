-- +goose Up
CREATE TABLE query_access_requests (
  id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Query access request identifier',
  kind VARCHAR(32) NOT NULL COMMENT 'Request kind: target_access or export_exception',
  target_resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Target database_instance resource ID',
  database_name VARCHAR(128) NOT NULL DEFAULT '' COMMENT 'Optional target database name; empty string means target-wide',
  requester_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Authenticated operator who submitted the request',
  reason VARCHAR(500) NOT NULL COMMENT 'Operator justification for the requested grant',
  requested_duration_minutes INT UNSIGNED NOT NULL COMMENT 'Requested grant lifetime in minutes (60, 240, or 1440)',
  status VARCHAR(16) NOT NULL DEFAULT 'pending' COMMENT 'Stored lifecycle state: pending, approved, rejected, revoked, or canceled',
  reviewer_user_id BIGINT UNSIGNED NULL COMMENT 'Administrator who reviewed or revoked the request; NULL while pending or if reviewer removed',
  decision_note VARCHAR(500) NOT NULL DEFAULT '' COMMENT 'Optional review or revocation note (required on rejection)',
  approved_duration_minutes INT UNSIGNED NULL COMMENT 'Approved grant lifetime in minutes (60, 240, or 1440); NULL unless approved',
  approved_at TIMESTAMP(3) NULL COMMENT 'UTC timestamp when the request was approved',
  expires_at TIMESTAMP(3) NULL COMMENT 'UTC timestamp when an approved grant expires',
  revoked_at TIMESTAMP(3) NULL COMMENT 'UTC timestamp when an active grant was revoked',
  created_at TIMESTAMP(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) COMMENT 'UTC creation timestamp',
  updated_at TIMESTAMP(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3) COMMENT 'UTC last update timestamp',
  CONSTRAINT chk_qar_kind CHECK (kind IN ('target_access', 'export_exception')),
  CONSTRAINT chk_qar_requested_duration CHECK (requested_duration_minutes IN (60, 240, 1440)),
  CONSTRAINT chk_qar_status CHECK (status IN ('pending', 'approved', 'rejected', 'revoked', 'canceled')),
  CONSTRAINT chk_qar_approved_duration CHECK (approved_duration_minutes IS NULL OR approved_duration_minutes IN (60, 240, 1440)),
  CONSTRAINT fk_qar_target_resource FOREIGN KEY (target_resource_id) REFERENCES resources(id) ON DELETE CASCADE,
  CONSTRAINT fk_qar_requester_user FOREIGN KEY (requester_user_id) REFERENCES users(id) ON DELETE CASCADE,
  CONSTRAINT fk_qar_reviewer_user FOREIGN KEY (reviewer_user_id) REFERENCES users(id) ON DELETE SET NULL,
  KEY ix_qar_requester_status (requester_user_id, status, id),
  KEY ix_qar_target_active (requester_user_id, target_resource_id, kind, status, expires_at),
  KEY ix_qar_status_created (status, created_at, id),
  KEY ix_qar_target_resource (target_resource_id),
  KEY ix_qar_reviewer_user (reviewer_user_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Time-bounded controlled query access and export exception approval requests';

-- +goose Down
DROP TABLE IF EXISTS query_access_requests;
