-- +goose Up
CREATE TABLE IF NOT EXISTS query_credential_secrets (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate primary key',
    credential_ref VARCHAR(128) NOT NULL COMMENT 'Opaque uppercase credential reference matching query_target_credentials.credential_ref',
    key_id VARCHAR(64) NOT NULL COMMENT 'Identifier of the AES-256-GCM key used to encrypt dsn_ciphertext',
    dsn_ciphertext TEXT NOT NULL COMMENT 'Versioned AES-256-GCM ciphertext envelope bound to credential_ref via AAD',
    updated_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator user ID that created or last rotated the managed secret',
    rotated_at TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when the managed secret was created or last rotated',
    created_at TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uq_query_credential_secrets_ref (credential_ref)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='AES-256-GCM encrypted managed query target credential secrets';

-- +goose Down
DROP TABLE IF EXISTS query_credential_secrets;
