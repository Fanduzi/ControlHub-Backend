-- +goose Up
CREATE TABLE IF NOT EXISTS user_mfa_recovery_codes (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT 'Primary key',
    user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id owning this one-time MFA recovery code',
    code_hash CHAR(64) NOT NULL COMMENT 'Hex HMAC-SHA256 digest of normalized one-time recovery code',
    used_at DATETIME(6) NULL COMMENT 'UTC timestamp when consumed; NULL while unused',
    created_at DATETIME(6) NOT NULL COMMENT 'UTC creation timestamp',
    PRIMARY KEY (id),
    UNIQUE KEY uk_user_mfa_recovery_code_hash (user_id, code_hash),
    KEY idx_user_mfa_recovery_user_unused (user_id, used_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='One-time HMAC-SHA256 hashed TOTP MFA recovery codes for zero-lockout login';

CREATE TABLE IF NOT EXISTS auth_login_rate_limits (
    scope_key VARCHAR(128) NOT NULL COMMENT 'Hashed/namespaced rate-limit bucket key (ip or account)',
    failure_count INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Consecutive failures in current window',
    window_started_at DATETIME(6) NOT NULL COMMENT 'UTC start of current failure window',
    blocked_until DATETIME(6) NULL COMMENT 'UTC lockout expiry when blocked; NULL when not locked',
    updated_at DATETIME(6) NOT NULL COMMENT 'UTC last update timestamp for pruning',
    PRIMARY KEY (scope_key),
    KEY idx_auth_login_rate_limits_updated (updated_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Multi-replica shared login rate-limit buckets keyed by normalized IP or account scope';

-- +goose Down
DROP TABLE IF EXISTS auth_login_rate_limits;
DROP TABLE IF EXISTS user_mfa_recovery_codes;
