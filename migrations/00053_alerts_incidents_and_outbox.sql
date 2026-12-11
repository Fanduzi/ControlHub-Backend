-- +goose Up
ALTER TABLE governance_webhooks
    ADD COLUMN team_id BIGINT UNSIGNED NULL
    COMMENT 'Optional owning teams.id routing scope; NULL denotes an admin-explicit global webhook'
    AFTER is_active,
    ADD KEY idx_governance_webhooks_team (team_id, is_active),
    ADD CONSTRAINT fk_governance_webhooks_team FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE RESTRICT;

CREATE TABLE IF NOT EXISTS ops_event_outbox (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate durable outbox event primary key',
    event_uuid CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Immutable UUIDv4 used to derive deterministic per-target X-ControlHub-Delivery-Id headers',
    event_type VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Closed-allowlist operational event type (e.g. incident.triggered)',
    aggregate_id BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Owning aggregate identifier (e.g. incidents.id) for per-aggregate FIFO claim ordering',
    aggregate_version BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Monotonic aggregate state version at enqueue time for staleness/supersession detection',
    dedupe_key VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Idempotent enqueue deduplication key',
    team_id BIGINT UNSIGNED NULL COMMENT 'Optional owning teams.id for ADR-3 team-scoped webhook routing; NULL routes to global webhooks only',
    payload_json MEDIUMTEXT NOT NULL COMMENT 'Allowlist-only typed incident JSON payload (never raw alert annotations, emails, or generatorURL)',
    status ENUM('pending','leased','delivered','superseded','dead_letter') NOT NULL DEFAULT 'pending' COMMENT 'Durable outbox lifecycle state',
    attempts INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Claim attempts performed (incremented atomically at claim time to catch crash-poison rows)',
    max_attempts INT UNSIGNED NOT NULL DEFAULT 8 COMMENT 'Maximum claim attempts before dead_letter retirement',
    claimable_at DATETIME(6) NOT NULL COMMENT 'Single indexed UTC eligibility time (next_attempt_at for pending, lease_expires_at for leased)',
    lease_token CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Random fencing token verified on completion via WHERE id=? AND lease_token=?',
    lease_owner VARCHAR(128) NULL COMMENT 'Replica identifier that acquired the active lease',
    lease_expires_at DATETIME(6) NULL COMMENT 'UTC timestamp when an uncompleted lease becomes reclaimable by another replica',
    last_error VARCHAR(500) NULL COMMENT 'Bounded sanitized summary of the most recent delivery failure',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC event creation timestamp',
    delivered_at DATETIME(6) NULL COMMENT 'UTC timestamp when all active target deliveries succeeded',
    UNIQUE KEY uk_ops_outbox_uuid (event_uuid),
    UNIQUE KEY uk_ops_outbox_dedupe (dedupe_key),
    KEY idx_ops_outbox_claim (status, claimable_at, id),
    KEY idx_ops_outbox_agg (aggregate_id, status, id),
    KEY idx_ops_outbox_team (team_id),
    CONSTRAINT fk_ops_outbox_team FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='HA multi-replica transactional outbox using single claimable_at index, fencing tokens, and DB NOW(6)';

CREATE TABLE IF NOT EXISTS ops_event_deliveries (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate per-target outbox delivery tracking key',
    outbox_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent ops_event_outbox.id',
    webhook_id BIGINT UNSIGNED NOT NULL COMMENT 'Target governance_webhooks.id',
    delivery_id VARCHAR(68) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Deterministic idempotent X-ControlHub-Delivery-Id = whd_<sha256(event_uuid||webhook_id)>',
    status ENUM('pending','succeeded','failed','superseded') NOT NULL DEFAULT 'pending' COMMENT 'Per-target delivery state preventing duplicate re-sends on partial retries',
    attempts INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Attempts sent to this specific webhook target',
    http_status INT NULL COMMENT 'Last HTTP status returned by the webhook target',
    last_error VARCHAR(500) NULL COMMENT 'Bounded sanitized summary of the last target error',
    next_attempt_at DATETIME(6) NOT NULL COMMENT 'UTC timestamp when this target is next eligible for retry',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    completed_at DATETIME(6) NULL COMMENT 'UTC completion timestamp when terminal',
    UNIQUE KEY uk_ops_event_deliveries_target (outbox_id, webhook_id),
    KEY idx_ops_event_deliveries_retry (outbox_id, status, next_attempt_at),
    CONSTRAINT fk_ops_event_deliveries_outbox FOREIGN KEY (outbox_id) REFERENCES ops_event_outbox(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Per-target durable webhook fan-out tracking for ops_event_outbox rows';

ALTER TABLE governance_webhook_deliveries
    ADD COLUMN outbox_event_id BIGINT UNSIGNED NULL
    COMMENT 'Optional ops_event_outbox.id that originated this durable delivery'
    AFTER replayed_from_id,
    ADD UNIQUE KEY uk_webhook_deliveries_outbox_target (outbox_event_id, webhook_id),
    ADD CONSTRAINT fk_webhook_deliveries_outbox FOREIGN KEY (outbox_event_id) REFERENCES ops_event_outbox(id) ON DELETE RESTRICT;

CREATE TABLE IF NOT EXISTS alert_integrations (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate alert integration primary key',
    integration_key CHAR(43) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Case-sensitive 256-bit base64url intake key for POST /api/v1/alert-webhooks/{integrationKey}',
    name VARCHAR(120) NOT NULL COMMENT 'Human-readable alert integration display name',
    provider ENUM('alertmanager','grafana','cloudmonitor','generic') NOT NULL COMMENT 'Inbound alert provider adapter',
    secret_sha256 BINARY(32) NOT NULL COMMENT 'Raw 32-byte SHA-256 digest of the opaque chai_ integration secret compared in constant time',
    hmac_enabled TINYINT(1) NOT NULL DEFAULT 0 COMMENT 'When 1, requires HMAC-SHA256 signature over timestamp.body within +/-300s replay window',
    secret_ciphertext TEXT NULL COMMENT 'AAD-bound AES-256-GCM encrypted integration secret for optional HMAC verification; never exposed via API',
    external_system VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Optional canonical external_system key for exact resource_external_identifiers correlation',
    allowed_environment_id BIGINT UNSIGNED NULL COMMENT 'Optional environments.id boundary; CI matches outside this environment are treated as uncorrelated',
    allowed_owner_id BIGINT UNSIGNED NULL COMMENT 'Optional owners.id boundary; CI matches outside this owner are treated as uncorrelated',
    default_environment_id BIGINT UNSIGNED NULL COMMENT 'Fallback environments.id for denormalized scope_environment_id and tier derivation',
    default_team_id BIGINT UNSIGNED NULL COMMENT 'Fallback owning teams.id (server-owned; never overridden by alert labels)',
    max_priority ENUM('P1','P2','P3','P4') NOT NULL DEFAULT 'P1' COMMENT 'Ceiling capping server-derived incident priority for alerts from this integration',
    is_active TINYINT(1) NOT NULL DEFAULT 1 COMMENT 'Whether inbound alert intake is currently enabled',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Administrator users.id that created this integration',
    updated_by_user_id BIGINT UNSIGNED NULL COMMENT 'Administrator users.id that last modified or rotated this integration',
    last_ingested_at DATETIME(6) NULL COMMENT 'UTC timestamp of the most recent accepted intake batch',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_alert_integrations_key (integration_key),
    KEY idx_alert_integrations_default_team (default_team_id),
    KEY idx_alert_integrations_default_env (default_environment_id),
    CONSTRAINT fk_alert_integrations_allowed_env FOREIGN KEY (allowed_environment_id) REFERENCES environments(id) ON DELETE RESTRICT,
    CONSTRAINT fk_alert_integrations_allowed_owner FOREIGN KEY (allowed_owner_id) REFERENCES owners(id) ON DELETE RESTRICT,
    CONSTRAINT fk_alert_integrations_default_env FOREIGN KEY (default_environment_id) REFERENCES environments(id) ON DELETE RESTRICT,
    CONSTRAINT fk_alert_integrations_default_team FOREIGN KEY (default_team_id) REFERENCES teams(id) ON DELETE RESTRICT,
    CONSTRAINT fk_alert_integrations_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_alert_integrations_updated_by FOREIGN KEY (updated_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Scoped inbound alert intake channels with binary SHA-256 secret digests and anti-spoofing bounds';

CREATE TABLE IF NOT EXISTS alert_silences (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate silence window primary key',
    kind VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'silence' COMMENT 'Window kind: silence in v1.2.0; maintenance_window or change_freeze in v1.3.0',
    name VARCHAR(120) NOT NULL COMMENT 'Human-readable suppression window title',
    reason VARCHAR(500) NOT NULL DEFAULT '' COMMENT 'Operator justification for suppressing matching alerts',
    scope_environment_id BIGINT UNSIGNED NULL COMMENT 'Denormalized environments.id scope bound (NULL requires admin for global windows)',
    scope_owner_id BIGINT UNSIGNED NULL COMMENT 'Denormalized owners.id scope bound',
    team_id BIGINT UNSIGNED NULL COMMENT 'Optional owning teams.id scope bound',
    resource_id BIGINT UNSIGNED NULL COMMENT 'Optional CMDB resources.id filter',
    severity ENUM('critical','high','warning','info') NULL COMMENT 'Optional alert severity filter',
    matchers_json TEXT NULL COMMENT 'Optional bounded JSON object of exact labelKey -> labelValue matchers (max 16 pairs)',
    starts_at DATETIME(6) NOT NULL COMMENT 'UTC inclusive half-open window start',
    ends_at DATETIME(6) NOT NULL COMMENT 'UTC exclusive half-open window end (max 7 days for silences)',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id that created this window',
    approved_by_user_id BIGINT UNSIGNED NULL COMMENT 'Optional approver users.id (forward-compat for v1.3.0 change_freeze approval)',
    expired_by_user_id BIGINT UNSIGNED NULL COMMENT 'Operator users.id that manually expired this window early',
    expired_at DATETIME(6) NULL COMMENT 'UTC timestamp when manually expired early; NULL if not manually expired',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    KEY idx_alert_silences_active (expired_at, starts_at, ends_at),
    KEY idx_alert_silences_scope (scope_environment_id, scope_owner_id, team_id),
    KEY idx_alert_silences_resource (resource_id),
    CONSTRAINT chk_alert_silences_window CHECK (ends_at > starts_at),
    CONSTRAINT fk_alert_silences_scope_env FOREIGN KEY (scope_environment_id) REFERENCES environments(id) ON DELETE RESTRICT,
    CONSTRAINT fk_alert_silences_scope_owner FOREIGN KEY (scope_owner_id) REFERENCES owners(id) ON DELETE RESTRICT,
    CONSTRAINT fk_alert_silences_team FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE RESTRICT,
    CONSTRAINT fk_alert_silences_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE RESTRICT,
    CONSTRAINT fk_alert_silences_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_alert_silences_approved_by FOREIGN KEY (approved_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_alert_silences_expired_by FOREIGN KEY (expired_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Scoped half-open suppression windows (silences now; maintenance_window and change_freeze in v1.3.0)';

CREATE TABLE IF NOT EXISTS incidents (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate incident primary key',
    incident_key VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Stable human-readable identifier (e.g. INC-000001)',
    integration_id BIGINT UNSIGNED NULL COMMENT 'Originating alert_integrations.id for alert-sourced incidents; NULL for manual incidents',
    title VARCHAR(240) NOT NULL COMMENT 'Bounded incident headline',
    summary VARCHAR(1000) NOT NULL DEFAULT '' COMMENT 'Bounded incident context summary',
    severity ENUM('p1','p2','p3','p4') NOT NULL COMMENT 'Server-derived operational priority capped by integration max_priority',
    status ENUM('triggered','acknowledged','mitigated','resolved') NOT NULL DEFAULT 'triggered' COMMENT 'Current incident lifecycle state',
    source ENUM('alert','manual') NOT NULL DEFAULT 'alert' COMMENT 'Origin of the incident: automated alert intake or manual creation',
    group_key_sha256 BINARY(32) NULL COMMENT 'Server-computed SHA-256 of canonical alert group key',
    open_group_key VARBINARY(32) AS (IF(status <> 'resolved', group_key_sha256, NULL)) STORED COMMENT 'Partial-unique generated key enforcing at most one open incident per (integration_id, group_key)',
    rule_key VARBINARY(64) NULL COMMENT 'Stable alert rule identity (Grafana rule UID or Prometheus alertname+group hash) for v1.3.0 runbooks',
    suppression_kind VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Suppression provenance kind (silence now; maintenance_window or change_freeze in v1.3.0)',
    suppressed_by_id BIGINT UNSIGNED NULL COMMENT 'Originating suppression window identifier when paging was suppressed',
    resource_id BIGINT UNSIGNED NULL COMMENT 'Optional correlated CMDB resources.id (re-filtered under reader AccessScope at GET time)',
    scope_environment_id BIGINT UNSIGNED NULL COMMENT 'Immutable denormalized environments.id snapshot for fail-closed AccessScope filtering',
    scope_owner_id BIGINT UNSIGNED NULL COMMENT 'Immutable denormalized owners.id snapshot for fail-closed AccessScope filtering',
    owning_team_id BIGINT UNSIGNED NULL COMMENT 'Resolved owning teams.id from resource owner bridge or integration default team',
    assignee_user_id BIGINT UNSIGNED NULL COMMENT 'Optional incident commander users.id',
    correlation_snapshot_version BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Control-plane RCU snapshot epoch observed when correlating this incident',
    postmortem_summary MEDIUMTEXT NULL COMMENT 'Optional postmortem executive summary',
    postmortem_root_cause TEXT NULL COMMENT 'Optional postmortem root cause analysis',
    postmortem_action_items TEXT NULL COMMENT 'Optional postmortem follow-up action items',
    postmortem_updated_at DATETIME(6) NULL COMMENT 'UTC timestamp of the last postmortem update',
    triggered_at DATETIME(6) NOT NULL COMMENT 'UTC timestamp when the incident was triggered',
    acknowledged_at DATETIME(6) NULL COMMENT 'UTC timestamp when an operator acknowledged the incident',
    mitigated_at DATETIME(6) NULL COMMENT 'UTC timestamp when impact was mitigated',
    resolved_at DATETIME(6) NULL COMMENT 'UTC timestamp when an operator resolved the incident',
    created_by_user_id BIGINT UNSIGNED NULL COMMENT 'Operator users.id for manual incidents; NULL for alert-triggered incidents',
    acknowledged_by_user_id BIGINT UNSIGNED NULL COMMENT 'Operator users.id that acknowledged the incident',
    resolved_by_user_id BIGINT UNSIGNED NULL COMMENT 'Operator users.id that resolved the incident',
    version BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic state version included in outbox payloads for staleness detection',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_incidents_key (incident_key),
    UNIQUE KEY uk_incidents_open_group (integration_id, open_group_key),
    KEY idx_incidents_scope_status (scope_environment_id, scope_owner_id, status, id),
    KEY idx_incidents_status_sev (status, severity, triggered_at),
    KEY idx_incidents_team_status (owning_team_id, status, id),
    KEY idx_incidents_resource_status (resource_id, status),
    KEY idx_incidents_integration_created (integration_id, created_at),
    KEY idx_incidents_rule (integration_id, rule_key),
    CONSTRAINT fk_incidents_integration FOREIGN KEY (integration_id) REFERENCES alert_integrations(id) ON DELETE RESTRICT,
    CONSTRAINT fk_incidents_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE SET NULL,
    CONSTRAINT fk_incidents_scope_env FOREIGN KEY (scope_environment_id) REFERENCES environments(id) ON DELETE RESTRICT,
    CONSTRAINT fk_incidents_scope_owner FOREIGN KEY (scope_owner_id) REFERENCES owners(id) ON DELETE RESTRICT,
    CONSTRAINT fk_incidents_team FOREIGN KEY (owning_team_id) REFERENCES teams(id) ON DELETE RESTRICT,
    CONSTRAINT fk_incidents_assignee FOREIGN KEY (assignee_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_incidents_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_incidents_ack_by FOREIGN KEY (acknowledged_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_incidents_resolved_by FOREIGN KEY (resolved_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='CMDB-correlated operational incidents with immutable denormalized scope, partial-unique open group dedupe, and v1.3.0 rule/suppression hooks';

CREATE TABLE IF NOT EXISTS alerts (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate normalized alert primary key',
    integration_id BIGINT UNSIGNED NOT NULL COMMENT 'Originating alert_integrations.id',
    fingerprint_sha256 BINARY(32) NOT NULL COMMENT 'Server-computed SHA-256 of sorted canonical alert labels and rule identity',
    active_key VARBINARY(32) AS (IF(status = 'firing', fingerprint_sha256, NULL)) STORED COMMENT 'Partial-unique generated key preventing duplicate concurrent firing rows while preserving resolved history',
    rule_key VARBINARY(64) NULL COMMENT 'Stable alert rule identity (Grafana rule UID or Prometheus alertname+group hash)',
    provider ENUM('alertmanager','grafana','cloudmonitor','generic') NOT NULL COMMENT 'Inbound provider adapter that normalized this alert',
    status ENUM('firing','resolved','suppressed') NOT NULL COMMENT 'Normalized alert lifecycle status',
    severity ENUM('critical','high','warning','info') NOT NULL COMMENT 'Normalized alert severity',
    title VARCHAR(240) NOT NULL COMMENT 'Bounded alert title',
    summary VARCHAR(1000) NOT NULL DEFAULT '' COMMENT 'Bounded sanitized alert summary (never sent in outbound webhooks)',
    labels_json TEXT NOT NULL COMMENT 'Sanitized bounded JSON map of alert labels (max 64 keys)',
    generator_url VARCHAR(512) NULL COMMENT 'Validated https?:// source alert URL; NULL when absent or unsafe scheme',
    runbook_url VARCHAR(512) NULL COMMENT 'Validated https?:// runbook URL; NULL when absent or unsafe scheme',
    resource_id BIGINT UNSIGNED NULL COMMENT 'Optional exact-matched CMDB resources.id within integration allowed scope',
    scope_environment_id BIGINT UNSIGNED NULL COMMENT 'Immutable denormalized environments.id snapshot for AccessScope filtering',
    scope_owner_id BIGINT UNSIGNED NULL COMMENT 'Immutable denormalized owners.id snapshot for AccessScope filtering',
    owning_team_id BIGINT UNSIGNED NULL COMMENT 'Resolved owning teams.id',
    incident_id BIGINT UNSIGNED NULL COMMENT 'Linked incidents.id when alert opened or attached to an incident',
    suppression_kind VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Suppression provenance kind (silence now; maintenance_window or change_freeze in v1.3.0)',
    suppressed_by_id BIGINT UNSIGNED NULL COMMENT 'Originating alert_silences.id when suppressed',
    fired_count INT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Count of firing observations deduplicated onto this active alert row',
    first_seen_at DATETIME(6) NOT NULL COMMENT 'UTC timestamp of first observation',
    last_seen_at DATETIME(6) NOT NULL COMMENT 'UTC timestamp of most recent observation',
    resolved_at DATETIME(6) NULL COMMENT 'UTC timestamp when alert transitioned to resolved',
    UNIQUE KEY uk_alerts_integration_active (integration_id, active_key),
    KEY idx_alerts_integration_fp (integration_id, fingerprint_sha256, id),
    KEY idx_alerts_incident (incident_id, last_seen_at),
    KEY idx_alerts_scope (scope_environment_id, scope_owner_id, status, id),
    KEY idx_alerts_rule (integration_id, rule_key),
    CONSTRAINT fk_alerts_integration FOREIGN KEY (integration_id) REFERENCES alert_integrations(id) ON DELETE RESTRICT,
    CONSTRAINT fk_alerts_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE SET NULL,
    CONSTRAINT fk_alerts_scope_env FOREIGN KEY (scope_environment_id) REFERENCES environments(id) ON DELETE RESTRICT,
    CONSTRAINT fk_alerts_scope_owner FOREIGN KEY (scope_owner_id) REFERENCES owners(id) ON DELETE RESTRICT,
    CONSTRAINT fk_alerts_team FOREIGN KEY (owning_team_id) REFERENCES teams(id) ON DELETE RESTRICT,
    CONSTRAINT fk_alerts_incident FOREIGN KEY (incident_id) REFERENCES incidents(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Server-fingerprinted normalized alerts with partial-unique active firing key and immutable scope columns';

CREATE TABLE IF NOT EXISTS incident_timeline_events (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate incident timeline event primary key',
    incident_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent incidents.id (RESTRICT — incident evidence is never cascaded away)',
    event_type VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Application-allowlisted timeline event kind (VARCHAR avoids hot ALTERs in v1.3.0)',
    actor_user_id BIGINT UNSIGNED NULL COMMENT 'Operator users.id when human-initiated; NULL for automated alert/system events',
    message VARCHAR(1000) NOT NULL COMMENT 'Bounded human-readable timeline event summary',
    metadata_json TEXT NULL COMMENT 'Optional sanitized JSON metadata (IDs and enums only)',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC event creation timestamp',
    KEY idx_incident_timeline_inc (incident_id, id),
    CONSTRAINT fk_incident_timeline_incident FOREIGN KEY (incident_id) REFERENCES incidents(id) ON DELETE RESTRICT,
    CONSTRAINT fk_incident_timeline_actor FOREIGN KEY (actor_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Append-only operational timeline for incident transitions, alerts, notes, and evidence links';

CREATE TABLE IF NOT EXISTS incident_links (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate incident link primary key',
    incident_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent incidents.id',
    link_type VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Linked entity type: investigation in v1.2.0; runbook, change, or deployment in v1.3.0',
    target_id BIGINT UNSIGNED NOT NULL COMMENT 'Referenced entity primary key (re-filtered under reader AccessScope at GET time)',
    target_version INT UNSIGNED NULL COMMENT 'Optional target version snapshot (used by versioned runbooks in v1.3.0)',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id that attached this link',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC link creation timestamp',
    UNIQUE KEY uk_incident_links_target (incident_id, link_type, target_id),
    KEY idx_incident_links_type_target (link_type, target_id),
    CONSTRAINT fk_incident_links_incident FOREIGN KEY (incident_id) REFERENCES incidents(id) ON DELETE RESTRICT,
    CONSTRAINT fk_incident_links_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Generic incident evidence link table supporting investigations now and runbooks/changes in v1.3.0';

CREATE TABLE IF NOT EXISTS alert_ingest_rate_limits (
    scope_key VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY COMMENT 'Shared HA bucket key: fail:<hash(ip+key)> for auth failures or int:<id> for authenticated ingest',
    request_count INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Requests observed inside the active window',
    window_started_at DATETIME(6) NOT NULL COMMENT 'UTC start of the current fixed window',
    blocked_until DATETIME(6) NULL COMMENT 'UTC timestamp until which requests are rejected with 429',
    updated_at DATETIME(6) NOT NULL COMMENT 'UTC timestamp of last mutation for bounded stale-row pruning',
    KEY idx_alert_ingest_rl_updated (updated_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Multi-replica shared rate-limit buckets for alert webhook authentication failures and intake bursts';

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v120_alerts_incidents_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v120_alerts_incidents_down()
BEGIN
    IF EXISTS (SELECT 1 FROM incidents LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop incidents table while incident evidence rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM incident_timeline_events LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop incident_timeline_events while timeline evidence rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM incident_links LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop incident_links while linked evidence rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM alerts LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop alerts table while alert evidence rows exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v120_alerts_incidents_down();
DROP PROCEDURE guard_v120_alerts_incidents_down;

ALTER TABLE governance_webhook_deliveries
    DROP FOREIGN KEY fk_webhook_deliveries_outbox,
    DROP INDEX uk_webhook_deliveries_outbox_target,
    DROP COLUMN outbox_event_id;

DROP TABLE IF EXISTS alert_ingest_rate_limits;
DROP TABLE IF EXISTS incident_links;
DROP TABLE IF EXISTS incident_timeline_events;
DROP TABLE IF EXISTS alerts;
DROP TABLE IF EXISTS incidents;
DROP TABLE IF EXISTS alert_silences;
DROP TABLE IF EXISTS alert_integrations;
DROP TABLE IF EXISTS ops_event_deliveries;
DROP TABLE IF EXISTS ops_event_outbox;

ALTER TABLE governance_webhooks
    DROP FOREIGN KEY fk_governance_webhooks_team,
    DROP INDEX idx_governance_webhooks_team,
    DROP COLUMN team_id;
