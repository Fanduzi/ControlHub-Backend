-- +goose Up
CREATE TABLE IF NOT EXISTS active_query_leases (
    active_id VARCHAR(64) NOT NULL PRIMARY KEY COMMENT 'Opaque in-flight active query identifier (aq_<32 hex>)',
    replica_id VARCHAR(64) NOT NULL COMMENT 'Owning ControlHub server replica identifier running this query',
    target_resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Governed query target resources.id',
    target_display_name VARCHAR(255) NOT NULL COMMENT 'Target display name snapshot at query registration time',
    engine VARCHAR(32) NOT NULL COMMENT 'Target query engine identifier (mysql, tidb, postgresql, clickhouse, redis, mongodb)',
    database_name VARCHAR(128) NOT NULL DEFAULT '' COMMENT 'Resolved database name for the active query',
    schema_name VARCHAR(128) NULL COMMENT 'Optional schema namespace for the active query',
    actor_type VARCHAR(16) NOT NULL COMMENT 'Authenticated actor category: operator or machine',
    actor_user_id BIGINT UNSIGNED NULL COMMENT 'Operator users.id when executed by a human operator',
    actor_email VARCHAR(255) NULL COMMENT 'Operator email snapshot when executed by a human operator',
    actor_machine_principal_id BIGINT UNSIGNED NULL COMMENT 'Machine principal ID when executed by a machine credential',
    actor_machine_principal_name VARCHAR(128) NULL COMMENT 'Machine principal name snapshot when executed by a machine credential',
    owner_user_id BIGINT UNSIGNED NULL COMMENT 'Owning operator users.id for owner visibility (operator or personal machine owner)',
    started_at TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when the active query started',
    heartbeat_at TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp of the owning replica most recent liveness heartbeat',
    cancel_requested_at TIMESTAMP(6) NULL COMMENT 'UTC timestamp when cancellation was first requested, or NULL while running',
    killed_by_user_id BIGINT UNSIGNED NULL COMMENT 'Operator users.id that first requested cancellation, or NULL while running',
    KEY idx_active_query_leases_heartbeat (heartbeat_at),
    KEY idx_active_query_leases_replica_cancel (replica_id, cancel_requested_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Multi-replica in-flight governed query leases and cross-replica cancellation signals (never raw SQL)';

CREATE TABLE IF NOT EXISTS user_mfa_totp (
    user_id BIGINT UNSIGNED NOT NULL PRIMARY KEY COMMENT 'Operator users.id owning this TOTP enrollment',
    secret_ciphertext TEXT NOT NULL COMMENT 'AAD-bound AES-256-GCM encrypted TOTP seed envelope',
    enabled TINYINT(1) NOT NULL DEFAULT 0 COMMENT 'Whether TOTP verification is active for login (0=pending enrollment, 1=enabled)',
    enrolled_at TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when TOTP enrollment was initiated',
    verified_at TIMESTAMP(6) NULL COMMENT 'UTC timestamp when TOTP enrollment was verified and enabled',
    last_used_step BIGINT NULL COMMENT 'Most recent accepted 30-second TOTP time step for replay prevention',
    updated_at TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp'
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Optional RFC 6238 TOTP MFA enrollments with encrypted seeds and replay-step state';

-- +goose Down
DROP TABLE IF EXISTS user_mfa_totp;
DROP TABLE IF EXISTS active_query_leases;
