-- +goose Up
-- Admin-verified bindings between ControlHub operators and external enterprise IM users
-- (Slack, Feishu, WeCom, DingTalk) scoped strictly to an explicit external tenant/workspace/corp ID (ADR-6).
CREATE TABLE IF NOT EXISTS user_im_identities (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate IM identity binding primary key',
    user_id BIGINT UNSIGNED NOT NULL COMMENT 'ControlHub operator users.id bound to this external IM account',
    provider VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Closed IM provider allowlist: slack, feishu, wecom, or dingtalk',
    external_tenant_id VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Provider workspace/tenant/corp ID (Slack team_id, Feishu tenant_key, WeCom CorpID, DingTalk corpId)',
    external_user_id VARCHAR(191) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Provider external user ID (Slack user_id, Feishu open_id, WeCom userid, DingTalk userid)',
    display_handle VARCHAR(128) NOT NULL DEFAULT '' COMMENT 'Optional non-authoritative IM display handle for admin visibility',
    verified_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Administrator users.id who verified and bound this identity',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC binding creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC binding last update timestamp',
    UNIQUE KEY uk_im_identity_provider_tenant_user (provider, external_tenant_id, external_user_id),
    UNIQUE KEY uk_im_identity_user_provider_tenant (user_id, provider, external_tenant_id),
    KEY idx_im_identity_user (user_id),
    CONSTRAINT fk_im_identity_user FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT fk_im_identity_verified_by FOREIGN KEY (verified_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT chk_im_identity_provider CHECK (provider IN ('slack', 'feishu', 'wecom', 'dingtalk')),
    CONSTRAINT chk_im_identity_tenant_nonempty CHECK (external_tenant_id <> ''),
    CONSTRAINT chk_im_identity_user_nonempty CHECK (external_user_id <> '')
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Admin-verified operator-to-IM user bindings for zero-trust non-production interactive approval callbacks';

-- Per-channel inbound IM interactive callback configurations with Vault-encrypted signing secrets
-- and explicit expected_tenant_id isolation (ADR-6, ADR-9).
CREATE TABLE IF NOT EXISTS im_callback_configs (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate IM callback configuration primary key',
    callback_key VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Server-generated random URL key for POST /api/v1/im-callbacks/{callbackKey}',
    name VARCHAR(128) NOT NULL COMMENT 'Human-readable IM callback channel name',
    provider VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Closed IM provider allowlist: slack, feishu, wecom, or dingtalk',
    expected_tenant_id VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Mandatory provider workspace/tenant/corp ID verified on every inbound callback',
    signing_secret_ciphertext TEXT NOT NULL COMMENT 'AAD-bound AES-256-GCM encrypted provider signing secret; never returned via API',
    signing_secret_key_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Vault encryption key identifier that sealed signing_secret_ciphertext',
    verification_token_ciphertext TEXT NULL COMMENT 'Optional AAD-bound AES-256-GCM encrypted provider verification/AES encryption key (Feishu/WeCom); never returned via API',
    verification_token_key_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Vault encryption key identifier that sealed verification_token_ciphertext',
    is_active TINYINT(1) NOT NULL DEFAULT 1 COMMENT 'Whether inbound callbacks are currently accepted on this channel',
    version BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic configuration version incremented on updates',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Administrator users.id who created this callback config',
    updated_by_user_id BIGINT UNSIGNED NULL COMMENT 'Administrator users.id who last modified this callback config',
    last_received_at DATETIME(6) NULL COMMENT 'UTC timestamp of the most recent verified callback received',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_im_callback_configs_key (callback_key),
    KEY idx_im_callback_configs_provider_active (provider, is_active),
    CONSTRAINT fk_im_cb_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_im_cb_updated_by FOREIGN KEY (updated_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT chk_im_cb_key_nonempty CHECK (callback_key <> ''),
    CONSTRAINT chk_im_cb_name_nonempty CHECK (name <> ''),
    CONSTRAINT chk_im_cb_provider CHECK (provider IN ('slack', 'feishu', 'wecom', 'dingtalk')),
    CONSTRAINT chk_im_cb_tenant_nonempty CHECK (expected_tenant_id <> ''),
    CONSTRAINT chk_im_cb_ver_pair CHECK ((verification_token_ciphertext IS NULL) = (verification_token_key_id IS NULL))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Vault-sealed inbound enterprise IM interactive approval callback channels';

-- Atomic HA replay-protection nonce store for verified IM callbacks (pruned via outbox maintenance loop).
CREATE TABLE IF NOT EXISTS im_callback_nonces (
    callback_config_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent im_callback_configs.id',
    nonce_sha256 BINARY(32) NOT NULL COMMENT 'SHA-256 digest of provider callback/action/event replay nonce',
    expires_at DATETIME(6) NOT NULL COMMENT 'UTC expiration timestamp after which nonce rows may be pruned',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC nonce recording timestamp',
    PRIMARY KEY (callback_config_id, nonce_sha256),
    KEY idx_im_nonces_expires (expires_at),
    CONSTRAINT fk_im_nonces_config FOREIGN KEY (callback_config_id) REFERENCES im_callback_configs(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='HA replay-protection nonces for inbound IM interactive approval callbacks';

-- Scoped inbound CI/CD deployment & change-receipt webhook channels with Vault-sealed chci_ secrets (ADR-8, ADR-9).
CREATE TABLE IF NOT EXISTS ci_integrations (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate CI/CD integration primary key',
    integration_key VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Server-generated random URL key for POST /api/v1/ci-webhooks/{integrationKey}',
    name VARCHAR(128) NOT NULL COMMENT 'Human-readable CI/CD integration display name',
    provider VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Closed CI provider allowlist: github_actions, gitlab_ci, argocd, or generic',
    secret_sha256 BINARY(32) NOT NULL COMMENT 'Raw 32-byte SHA-256 digest of the chci_ integration secret for constant-time token comparison',
    secret_ciphertext TEXT NOT NULL COMMENT 'AAD-bound AES-256-GCM encrypted integration secret for HMAC verification; never returned via API',
    secret_key_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Vault encryption key identifier that sealed secret_ciphertext',
    allowed_environment_id BIGINT UNSIGNED NULL COMMENT 'Optional environments.id boundary; CI receipts for services outside this environment are rejected',
    default_environment_id BIGINT UNSIGNED NULL COMMENT 'Optional fallback environments.id when payload omits environment selector',
    default_team_id BIGINT UNSIGNED NULL COMMENT 'Optional fallback owning teams.id for auto-created failure incidents',
    allowed_source_url_prefix VARCHAR(255) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Optional mandatory HTTPS prefix enforced on inbound deployment sourceUrl values',
    auto_create_incident_on_failure TINYINT(1) NOT NULL DEFAULT 0 COMMENT 'When 1, deduplicates an automated incident when a production deployment fails or rolls back',
    is_active TINYINT(1) NOT NULL DEFAULT 1 COMMENT 'Whether inbound CI/CD webhook receipts are currently accepted',
    version BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic configuration version incremented on updates',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Administrator users.id who created this CI/CD integration',
    updated_by_user_id BIGINT UNSIGNED NULL COMMENT 'Administrator users.id who last modified this CI/CD integration',
    last_ingested_at DATETIME(6) NULL COMMENT 'UTC timestamp of the most recent accepted CI/CD receipt',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_ci_integrations_key (integration_key),
    KEY idx_ci_integrations_provider_active (provider, is_active),
    CONSTRAINT fk_ci_int_allowed_env FOREIGN KEY (allowed_environment_id) REFERENCES environments(id) ON DELETE RESTRICT,
    CONSTRAINT fk_ci_int_default_env FOREIGN KEY (default_environment_id) REFERENCES environments(id) ON DELETE RESTRICT,
    CONSTRAINT fk_ci_int_default_team FOREIGN KEY (default_team_id) REFERENCES teams(id) ON DELETE RESTRICT,
    CONSTRAINT fk_ci_int_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_ci_int_updated_by FOREIGN KEY (updated_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT chk_ci_int_key_nonempty CHECK (integration_key <> ''),
    CONSTRAINT chk_ci_int_name_nonempty CHECK (name <> ''),
    CONSTRAINT chk_ci_int_provider CHECK (provider IN ('github_actions', 'gitlab_ci', 'argocd', 'generic'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Scoped inbound CI/CD deployment and change-receipt webhook integrations';

-- Extend service_deployments to attribute automated CI/CD receipts with a 3-way exclusive-or actor
-- constraint and generalized 512-char HTTPS source URLs (ADR-8 / [W2-P0-1]).
ALTER TABLE service_deployments
    ADD COLUMN actor_ci_integration_id BIGINT UNSIGNED NULL COMMENT 'CI/CD integration ci_integrations.id that recorded the receipt; mutually exclusive with user and machine actors' AFTER actor_machine_principal_id,
    ADD KEY idx_service_deployments_ci_int (actor_ci_integration_id),
    ADD CONSTRAINT fk_service_deployments_ci_int FOREIGN KEY (actor_ci_integration_id) REFERENCES ci_integrations(id) ON DELETE RESTRICT,
    DROP CHECK chk_service_deployment_actor,
    ADD CONSTRAINT chk_service_deployment_actor CHECK (((actor_user_id IS NOT NULL) + (actor_machine_principal_id IS NOT NULL) + (actor_ci_integration_id IS NOT NULL)) = 1),
    MODIFY COLUMN source_url VARCHAR(512) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'HTTPS deployment source/commit/pipeline URL identifying the deployed artifact';

-- Allow pure-Go cloud discovery runs in discovery_runs.source (ADR-10 / [W2-P0-1]).
ALTER TABLE discovery_runs
    DROP CHECK chk_discovery_runs_source,
    ADD CONSTRAINT chk_discovery_runs_source CHECK (source IN ('k8s', 'host', 'cloud', 'collector', 'manual'));

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v140_wave2_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v140_wave2_down()
BEGIN
    IF EXISTS (SELECT 1 FROM user_im_identities LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop user_im_identities while IM identity bindings exist';
    END IF;
    IF EXISTS (SELECT 1 FROM im_callback_configs LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop im_callback_configs while IM callback configurations exist';
    END IF;
    IF EXISTS (SELECT 1 FROM im_callback_nonces LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop im_callback_nonces while IM replay nonce rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM ci_integrations LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop ci_integrations while CI/CD integration rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM service_deployments WHERE actor_ci_integration_id IS NOT NULL OR CHAR_LENGTH(source_url) > 255 LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'CI-recorded or >255-char service deployment receipts must be reconciled before rollback';
    END IF;
    IF EXISTS (SELECT 1 FROM discovery_runs WHERE source = 'cloud' LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cloud discovery_runs rows must be reconciled before rollback';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v140_wave2_down();
DROP PROCEDURE guard_v140_wave2_down;

ALTER TABLE discovery_runs
    DROP CHECK chk_discovery_runs_source,
    ADD CONSTRAINT chk_discovery_runs_source CHECK (source IN ('k8s', 'host', 'collector', 'manual'));

ALTER TABLE service_deployments
    DROP FOREIGN KEY fk_service_deployments_ci_int,
    DROP INDEX idx_service_deployments_ci_int,
    DROP CHECK chk_service_deployment_actor,
    DROP COLUMN actor_ci_integration_id,
    ADD CONSTRAINT chk_service_deployment_actor CHECK ((actor_user_id IS NOT NULL) <> (actor_machine_principal_id IS NOT NULL)),
    MODIFY COLUMN source_url VARCHAR(255) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'GitHub commit that identifies the deployed source';

DROP TABLE IF EXISTS ci_integrations;
DROP TABLE IF EXISTS im_callback_nonces;
DROP TABLE IF EXISTS im_callback_configs;
DROP TABLE IF EXISTS user_im_identities;
