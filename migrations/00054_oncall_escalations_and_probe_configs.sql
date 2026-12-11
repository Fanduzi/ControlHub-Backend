-- +goose Up
ALTER TABLE ops_event_deliveries
    MODIFY COLUMN status ENUM('pending','succeeded','failed','rejected','superseded') NOT NULL DEFAULT 'pending'
    COMMENT 'Per-target delivery state preventing duplicate re-sends on partial retries or terminal rejections';

ALTER TABLE alerts
    ADD COLUMN suppressed_key VARBINARY(40) AS (
        IF(
            status = 'suppressed' AND suppressed_by_id IS NOT NULL,
            CONCAT(fingerprint_sha256, UNHEX(LPAD(HEX(suppressed_by_id), 16, '0'))),
            NULL
        )
    ) STORED COMMENT 'Partial-unique generated key deduplicating repeated suppressed firing alerts under the same active silence window'
    AFTER active_key,
    ADD UNIQUE KEY uk_alerts_integration_suppressed (integration_id, suppressed_key);

CREATE TABLE IF NOT EXISTS oncall_schedules (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate on-call schedule primary key',
    team_id BIGINT UNSIGNED NOT NULL COMMENT 'Owning teams.id (RESTRICT — never silently cascade operational schedules)',
    name VARCHAR(128) NOT NULL COMMENT 'Team-unique schedule display name',
    timezone VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'IANA timezone name evaluated in civil time with embedded tzdata',
    rotation_start_date DATE NOT NULL COMMENT 'Local civil calendar start date (YYYY-MM-DD) for shift index 0',
    handoff_time CHAR(5) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Local civil handoff time (HH:MM) in schedule timezone',
    shift_length_days INT UNSIGNED NOT NULL COMMENT 'Day-based shift length (1..365); month-based rotations are forbidden',
    active TINYINT(1) NOT NULL DEFAULT 1 COMMENT 'Whether schedule is active for escalation resolution',
    created_by BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id that created this schedule',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_oncall_schedules_team_name (team_id, name),
    KEY idx_oncall_schedules_team_active (team_id, active),
    CONSTRAINT chk_oncall_shift_days CHECK (shift_length_days >= 1 AND shift_length_days <= 365),
    CONSTRAINT fk_oncall_schedules_team FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE RESTRICT,
    CONSTRAINT fk_oncall_schedules_created_by FOREIGN KEY (created_by) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Team-owned civil-time on-call rotation schedules';

CREATE TABLE IF NOT EXISTS oncall_rotation_members (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate versioned rotation member entry key',
    schedule_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent oncall_schedules.id',
    position INT UNSIGNED NOT NULL COMMENT 'Zero-based slot order within this roster version',
    user_id BIGINT UNSIGNED NOT NULL COMMENT 'Responder users.id (RESTRICT — deactivated users never silently reshape rotations)',
    effective_from DATETIME(6) NOT NULL COMMENT 'Inclusive UTC instant when this roster version takes effect',
    effective_to DATETIME(6) NULL COMMENT 'Exclusive UTC instant when superseded by a newer roster version; NULL if open-ended',
    KEY idx_oncall_members_sched_window (schedule_id, effective_from, effective_to, position),
    KEY idx_oncall_members_user (user_id),
    CONSTRAINT fk_oncall_members_schedule FOREIGN KEY (schedule_id) REFERENCES oncall_schedules(id) ON DELETE CASCADE,
    CONSTRAINT fk_oncall_members_user FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Versioned on-call rotation member rosters preserving exact historical timelines across edits';

CREATE TABLE IF NOT EXISTS oncall_overrides (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate on-call override primary key',
    schedule_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent oncall_schedules.id',
    user_id BIGINT UNSIGNED NOT NULL COMMENT 'Covering responder users.id (active member of owning team)',
    starts_at DATETIME(6) NOT NULL COMMENT 'UTC inclusive half-open override start',
    ends_at DATETIME(6) NOT NULL COMMENT 'UTC exclusive half-open override end',
    reason VARCHAR(255) NOT NULL DEFAULT '' COMMENT 'Optional operator justification for the override',
    created_by BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id that recorded this override',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    KEY idx_oncall_overrides_window (schedule_id, starts_at, ends_at),
    KEY idx_oncall_overrides_user (user_id),
    CONSTRAINT chk_oncall_overrides_window CHECK (ends_at > starts_at),
    CONSTRAINT fk_oncall_overrides_schedule FOREIGN KEY (schedule_id) REFERENCES oncall_schedules(id) ON DELETE CASCADE,
    CONSTRAINT fk_oncall_overrides_user FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_oncall_overrides_created_by FOREIGN KEY (created_by) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Non-overlapping half-open UTC temporary on-call overrides';

CREATE TABLE IF NOT EXISTS escalation_policies (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate escalation policy primary key',
    team_id BIGINT UNSIGNED NOT NULL COMMENT 'Owning teams.id',
    name VARCHAR(128) NOT NULL COMMENT 'Team-unique escalation policy name',
    repeat_count INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Number of full repeat cycles after the last step (0..10)',
    is_default TINYINT(1) NOT NULL DEFAULT 0 COMMENT 'When 1, automatically attaches to newly triggered incidents owned by this team',
    active TINYINT(1) NOT NULL DEFAULT 1 COMMENT 'Whether policy is eligible for automatic attachment and escalation ticks',
    fallback_webhook_id BIGINT UNSIGNED NULL COMMENT 'Optional fallback governance_webhooks.id when all user/schedule steps resolve zero eligible responders',
    created_by BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id that created this policy',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_escalation_policies_team_name (team_id, name),
    KEY idx_escalation_policies_team_default (team_id, is_default, active),
    CONSTRAINT fk_escalation_policies_team FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE RESTRICT,
    CONSTRAINT fk_escalation_policies_fallback_wh FOREIGN KEY (fallback_webhook_id) REFERENCES governance_webhooks(id) ON DELETE SET NULL,
    CONSTRAINT fk_escalation_policies_created_by FOREIGN KEY (created_by) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Multi-tier team escalation policies with optional fallback webhook safety net';

CREATE TABLE IF NOT EXISTS escalation_steps (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate escalation step primary key',
    policy_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent escalation_policies.id',
    step_order INT UNSIGNED NOT NULL COMMENT '1-based step execution order within the policy',
    delay_minutes INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Wait duration in minutes before this step fires (0..1440)',
    target_type ENUM('oncall_schedule','user','team_webhook') NOT NULL COMMENT 'Escalation target kind',
    target_id BIGINT UNSIGNED NULL COMMENT 'Target ID: oncall_schedules.id, users.id, or optional governance_webhooks.id for team_webhook',
    UNIQUE KEY uk_escalation_steps_policy_order (policy_id, step_order),
    KEY idx_escalation_steps_target (target_type, target_id),
    CONSTRAINT chk_escalation_step_order CHECK (step_order >= 1 AND step_order <= 20),
    CONSTRAINT chk_escalation_step_delay CHECK (delay_minutes <= 1440),
    CONSTRAINT fk_escalation_steps_policy FOREIGN KEY (policy_id) REFERENCES escalation_policies(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Ordered escalation targets and delays for an escalation policy';

CREATE TABLE IF NOT EXISTS incident_escalation_state (
    incident_id BIGINT UNSIGNED NOT NULL PRIMARY KEY COMMENT 'Parent incidents.id (strict lock order: always lock incidents BEFORE incident_escalation_state)',
    policy_id BIGINT UNSIGNED NOT NULL COMMENT 'Attached escalation_policies.id',
    current_step_order INT UNSIGNED NOT NULL DEFAULT 1 COMMENT '1-based next escalation step order scheduled to execute',
    repeat_iteration INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Current 0-based repeat cycle count',
    active TINYINT(1) NOT NULL DEFAULT 1 COMMENT '1 while triggered and awaiting escalation; 0 once acknowledged, mitigated, resolved, or exhausted',
    next_escalation_at DATETIME(6) NULL COMMENT 'UTC eligibility timestamp computed strictly from DB NOW(6)',
    last_escalated_at DATETIME(6) NULL COMMENT 'UTC timestamp of the most recent escalation dispatch',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last state mutation timestamp',
    KEY idx_incident_esc_due (active, next_escalation_at, incident_id),
    KEY idx_incident_esc_policy (policy_id),
    CONSTRAINT fk_incident_esc_incident FOREIGN KEY (incident_id) REFERENCES incidents(id) ON DELETE RESTRICT,
    CONSTRAINT fk_incident_esc_policy FOREIGN KEY (policy_id) REFERENCES escalation_policies(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Per-incident HA escalation cursor polled via FOR UPDATE OF i, s SKIP LOCKED';

CREATE TABLE IF NOT EXISTS resource_probe_configs (
    resource_id BIGINT UNSIGNED NOT NULL PRIMARY KEY COMMENT 'Target resources.id (target host always comes from CMDB profile, never arbitrary URLs)',
    protocol ENUM('tcp','http','https','dns','tls') NOT NULL COMMENT 'Read-only health probe protocol',
    port INT UNSIGNED NULL COMMENT 'Optional override port (1..65535); defaults by profile/protocol when NULL',
    path VARCHAR(255) NULL COMMENT 'Optional HTTP/HTTPS probe path starting with / (no @, whitespace, or CR/LF)',
    expected_status INT UNSIGNED NULL COMMENT 'Optional expected HTTP status code (100..599; default 200)',
    tls_server_name VARCHAR(255) NULL COMMENT 'Optional TLS SNI server name override for https/tls verification',
    enabled TINYINT(1) NOT NULL DEFAULT 1 COMMENT 'Whether read-only probing is enabled for this resource',
    updated_by BIGINT UNSIGNED NULL COMMENT 'Admin users.id who last created or updated this probe configuration',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    KEY idx_resource_probe_enabled (enabled, protocol, resource_id),
    CONSTRAINT chk_resource_probe_port CHECK (port IS NULL OR (port >= 1 AND port <= 65535)),
    CONSTRAINT chk_resource_probe_status CHECK (expected_status IS NULL OR (expected_status >= 100 AND expected_status <= 599)),
    CONSTRAINT fk_resource_probe_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE CASCADE,
    CONSTRAINT fk_resource_probe_updated_by FOREIGN KEY (updated_by) REFERENCES users(id) ON DELETE SET NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Admin-governed typed read-only multi-protocol health probe configurations';

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v120_oncall_probes_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v120_oncall_probes_down()
BEGIN
    IF EXISTS (SELECT 1 FROM incident_escalation_state LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop incident_escalation_state while escalation state rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM oncall_schedules LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop oncall_schedules while on-call schedule rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM escalation_policies LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop escalation_policies while escalation policy rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM resource_probe_configs LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop resource_probe_configs while probe config rows exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v120_oncall_probes_down();
DROP PROCEDURE guard_v120_oncall_probes_down;

DROP TABLE IF EXISTS resource_probe_configs;
DROP TABLE IF EXISTS incident_escalation_state;
DROP TABLE IF EXISTS escalation_steps;
DROP TABLE IF EXISTS escalation_policies;
DROP TABLE IF EXISTS oncall_overrides;
DROP TABLE IF EXISTS oncall_rotation_members;
DROP TABLE IF EXISTS oncall_schedules;

ALTER TABLE alerts
    DROP INDEX uk_alerts_integration_suppressed,
    DROP COLUMN suppressed_key;

UPDATE ops_event_deliveries
SET status = 'failed'
WHERE status = 'rejected';

ALTER TABLE ops_event_deliveries
    MODIFY COLUMN status ENUM('pending','succeeded','failed','superseded') NOT NULL DEFAULT 'pending'
    COMMENT 'Per-target delivery state preventing duplicate re-sends on partial retries';
