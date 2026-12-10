-- +goose Up
ALTER TABLE environments
    ADD COLUMN tier ENUM('production','staging','development','test') NOT NULL DEFAULT 'production'
    COMMENT 'Canonical environment tier for production-safety policy, MFA gating, and workbook rules'
    AFTER slug;

UPDATE environments
SET tier = CASE
    WHEN LOWER(slug) IN ('staging', 'stage') OR LOWER(name) = 'staging' THEN 'staging'
    WHEN LOWER(slug) IN ('dev', 'development') OR LOWER(name) = 'development' THEN 'development'
    WHEN LOWER(slug) IN ('test', 'testing', 'qa') OR LOWER(name) = 'test' THEN 'test'
    ELSE 'production'
END;

CREATE TABLE IF NOT EXISTS teams (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate team primary key',
    slug VARCHAR(64) NOT NULL COMMENT 'Immutable lowercase join key for Git declarations, labels.team, and OIDC mapping',
    name VARCHAR(120) NOT NULL COMMENT 'Human-readable team display name',
    description VARCHAR(500) NOT NULL DEFAULT '' COMMENT 'Optional team description',
    owner_id BIGINT UNSIGNED NULL COMMENT 'Optional 1:1 bridge to CMDB owners.id ownership spine',
    archived_at DATETIME(6) NULL COMMENT 'UTC soft-archive timestamp; NULL when active',
    version BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic mutation version',
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP COMMENT 'UTC creation timestamp',
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_teams_slug (slug),
    UNIQUE KEY uk_teams_owner (owner_id),
    CONSTRAINT fk_teams_owner FOREIGN KEY (owner_id) REFERENCES owners(id) ON DELETE RESTRICT,
    CONSTRAINT chk_teams_slug CHECK (REGEXP_LIKE(slug, '^[a-z0-9][a-z0-9-]{0,63}$', 'c'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Multi-team organizational directory bridged 1:1 to CMDB owners';

CREATE TABLE IF NOT EXISTS team_members (
    team_id BIGINT UNSIGNED NOT NULL COMMENT 'Owning teams.id',
    user_id BIGINT UNSIGNED NOT NULL COMMENT 'Member users.id',
    role ENUM('lead','member') NOT NULL DEFAULT 'member' COMMENT 'Non-privileged team role metadata (v1.2 escalation target)',
    source ENUM('manual','oidc') NOT NULL DEFAULT 'manual' COMMENT 'Membership provenance; OIDC sync mutates only source=oidc rows',
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP COMMENT 'UTC membership creation timestamp',
    PRIMARY KEY (team_id, user_id),
    KEY idx_tm_user (user_id, team_id),
    CONSTRAINT fk_team_members_team FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE CASCADE,
    CONSTRAINT fk_team_members_user FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Team memberships for multi-team scoped RBAC';

CREATE TABLE IF NOT EXISTS team_scopes (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate scope primary key',
    team_id BIGINT UNSIGNED NOT NULL COMMENT 'Owning teams.id',
    environment_id BIGINT UNSIGNED NULL COMMENT 'Bound environments.id (NULL = any environment)',
    owner_id BIGINT UNSIGNED NULL COMMENT 'Bound owners.id (NULL = any owner)',
    env_key BIGINT UNSIGNED AS (COALESCE(environment_id, 0)) STORED COMMENT 'Generated uniqueness key for nullable environment_id',
    owner_key BIGINT UNSIGNED AS (COALESCE(owner_id, 0)) STORED COMMENT 'Generated uniqueness key for nullable owner_id',
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP COMMENT 'UTC creation timestamp',
    UNIQUE KEY uk_team_scope (team_id, env_key, owner_key),
    CONSTRAINT chk_team_scope_not_global CHECK (environment_id IS NOT NULL OR owner_id IS NOT NULL),
    CONSTRAINT fk_team_scopes_team FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE CASCADE,
    CONSTRAINT fk_team_scopes_env FOREIGN KEY (environment_id) REFERENCES environments(id) ON DELETE RESTRICT,
    CONSTRAINT fk_team_scopes_owner FOREIGN KEY (owner_id) REFERENCES owners(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Per-team scoped visibility bindings (AND within row, OR across rows/teams)';

ALTER TABLE users
    ADD COLUMN access_mode ENUM('global','scoped') NOT NULL DEFAULT 'global'
    COMMENT 'Explicit fail-closed visibility mode: global sees all resources, scoped sees only active team_scopes'
    AFTER is_active;

CREATE TABLE IF NOT EXISTS security_policies (
    id TINYINT NOT NULL PRIMARY KEY COMMENT 'Singleton row key (must equal 1)',
    require_mfa_for_admins TINYINT(1) NOT NULL DEFAULT 0 COMMENT 'Require TOTP MFA enrollment for active admin operators',
    require_mfa_for_production_access TINYINT(1) NOT NULL DEFAULT 0 COMMENT 'Require TOTP MFA enrollment before executing governed queries on production-tier targets',
    require_mfa_for_all_users TINYINT(1) NOT NULL DEFAULT 0 COMMENT 'Require TOTP MFA enrollment for all active operators',
    updated_by_user_id BIGINT UNSIGNED NULL COMMENT 'Operator users.id that last updated the policy; NULL when seeded or reset via CLI',
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP COMMENT 'UTC last update timestamp',
    CONSTRAINT chk_security_policies_singleton CHECK (id = 1)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Singleton workspace MFA enforcement policy';

INSERT INTO security_policies (
    id, require_mfa_for_admins, require_mfa_for_production_access, require_mfa_for_all_users, updated_by_user_id
) VALUES (1, 0, 0, 0, NULL)
ON DUPLICATE KEY UPDATE id = id;

ALTER TABLE governance_webhooks
    ADD COLUMN url_ciphertext TEXT NULL
    COMMENT 'AES-256-GCM encrypted full webhook URL (nullable for pre-00052 legacy rows)'
    AFTER url;

ALTER TABLE governance_webhook_deliveries
    MODIFY COLUMN payload_format VARCHAR(32) NOT NULL DEFAULT 'controlhub'
    COMMENT 'Outbound payload format: controlhub, slack, feishu, dingtalk, or wecom';

-- +goose Down
ALTER TABLE governance_webhook_deliveries
    MODIFY COLUMN payload_format VARCHAR(32) NOT NULL
    COMMENT 'Outbound payload format: controlhub, slack, feishu, or dingtalk';

ALTER TABLE governance_webhooks DROP COLUMN url_ciphertext;

DROP TABLE IF EXISTS security_policies;

ALTER TABLE users DROP COLUMN access_mode;

DROP TABLE IF EXISTS team_scopes;
DROP TABLE IF EXISTS team_members;
DROP TABLE IF EXISTS teams;

ALTER TABLE environments DROP COLUMN tier;
